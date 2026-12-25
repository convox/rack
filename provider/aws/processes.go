package aws

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/awserr"
	"github.com/aws/aws-sdk-go/service/cloudformation"
	"github.com/aws/aws-sdk-go/service/dynamodb"
	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/aws/aws-sdk-go/service/ecs"
	"github.com/convox/logger"
	"github.com/convox/rack/pkg/cache"
	"github.com/convox/rack/pkg/manifest"
	"github.com/convox/rack/pkg/manifest1"
	"github.com/convox/rack/pkg/structs"
	docker "github.com/fsouza/go-dockerclient"
	shellquote "github.com/kballard/go-shellquote"
)

// StatusCodePrefix is sent to the client to let it know the exit code is coming next
const StatusCodePrefix = "F1E49A85-0AD7-4AEF-A618-C249C6E6568D:"

const ecsExecSessionByte = '\x00'

type ecsExecSession struct {
	SessionID  string `json:"sessionId"`
	StreamURL  string `json:"streamUrl"`
	TokenValue string `json:"tokenValue"`
	Region     string `json:"region"`
}

// ProcessExec runs a command in an existing Process
func (p *Provider) ProcessExec(app, pid, command string, rw io.ReadWriter, opts structs.ProcessExecOptions) (int, error) {
	log := Logger.At("ProcessExec").Namespace("app=%q pid=%q command=%q", app, pid, command).Start()

	pss, err := p.ProcessList(app, structs.ProcessListOptions{})
	if err != nil {
		return -1, log.Error(err)
	}

	pidFound := false
	for _, ps := range pss {
		if ps.Id == pid {
			pidFound = true
			break
		}
	}

	if !pidFound {
		return -1, errorNotFound(fmt.Sprintf("process id not found for %s", app))
	}

	a, err := p.AppGet(app)
	if err != nil {
		return -1, log.Error(err)
	}

	useECSExec := p.ECSExec && a.Tags["Generation"] == "2"

	if useECSExec {
		code, err := p.processExecECS(app, pid, command, rw, opts, log)
		if err != nil {
			if reqErr, ok := err.(awserr.Error); ok {
				switch reqErr.Code() {
				case "InvalidParameterException":
					log.At("ProcessExec").Logf("audit-gap=true reason=pre-enable-task app=%s pid=%s", app, pid)
					fmt.Fprintf(rw, "\r\nWARNING: task was started before ECS Exec was enabled, falling back to Docker exec (this session will not appear in CloudTrail). Redeploy the app to enable ECS Exec on all tasks.\r\n")
					return p.processExecDocker(app, pid, command, rw, opts, a, log)
				case "AccessDeniedException":
					return -1, fmt.Errorf("ECS Exec access denied: verify the task role has ssmmessages permissions and the rack has ECSExec=Yes. Raw error: %s", reqErr.Message())
				case "TargetNotConnectedException":
					return -1, fmt.Errorf("container SSM agent is not ready; wait a few seconds and retry")
				}
			}
			return -1, log.Error(err)
		}
		return code, log.Success()
	}

	return p.processExecDocker(app, pid, command, rw, opts, a, log)
}

func (p *Provider) processExecDocker(app, pid, command string, rw io.ReadWriter, opts structs.ProcessExecOptions, a *structs.App, log *logger.Logger) (int, error) {
	dc, err := p.dockerClientFromPid(pid)
	if err != nil {
		if strings.Contains(err.Error(), "could not find instance") {
			return -1, fmt.Errorf("cannot exec into Fargate task without ECS Exec enabled; set ECSExec=Yes on the rack and redeploy")
		}
		return -1, err
	}

	c, err := p.dockerContainerFromPid(pid)
	if err != nil {
		return -1, err
	}

	cmd := []string{"sh", "-c", command}

	tty := cb(opts.Tty, true)

	if opts.Entrypoint != nil && *opts.Entrypoint {
		cmd = append(c.Config.Entrypoint, cmd...)
	} else {
		if a.Tags["Generation"] == "2" {
			cmd = append([]string{"/convox-env"}, cmd...)
		}
	}

	eres, err := dc.CreateExec(docker.CreateExecOptions{
		AttachStdin:  true,
		AttachStdout: true,
		AttachStderr: true,
		Tty:          tty,
		Cmd:          cmd,
		Container:    c.ID,
	})
	if err != nil {
		return -1, log.Error(err)
	}

	success := make(chan struct{})

	go func() {
		<-success
		if opts.Height != nil && opts.Width != nil {
			dc.ResizeExecTTY(eres.ID, *opts.Height, *opts.Width)
		}
		success <- struct{}{}
	}()

	err = dc.StartExec(eres.ID, docker.StartExecOptions{
		Detach:       false,
		Tty:          tty,
		InputStream:  io.NopCloser(rw),
		OutputStream: rw,
		ErrorStream:  rw,
		RawTerminal:  tty,
		Success:      success,
	})

	if err != nil {
		return -1, log.Error(err)
	}

	ires, err := dc.InspectExec(eres.ID)
	if err != nil {
		return -1, log.Error(err)
	}

	return ires.ExitCode, log.Success()
}

func (p *Provider) processExecECS(app, pid, command string, rw io.ReadWriter, opts structs.ProcessExecOptions, log *logger.Logger) (int, error) {
	arn, err := p.taskArnFromAppPid(app, pid)
	if err != nil {
		return -1, err
	}

	task, err := p.describeTask(arn)
	if err != nil {
		return -1, err
	}

	if task.TaskDefinitionArn == nil {
		return -1, fmt.Errorf("task has no task definition")
	}

	res, err := p.ecs().DescribeTaskDefinition(&ecs.DescribeTaskDefinitionInput{
		TaskDefinition: task.TaskDefinitionArn,
	})
	if err != nil {
		return -1, err
	}

	if len(res.TaskDefinition.ContainerDefinitions) < 1 {
		return -1, fmt.Errorf("no container definitions in task definition")
	}

	containerName := aws.StringValue(res.TaskDefinition.ContainerDefinitions[0].Name)

	tty := cb(opts.Tty, true)

	execRes, err := p.ecs().ExecuteCommand(&ecs.ExecuteCommandInput{
		Cluster:     aws.String(p.Cluster),
		Task:        aws.String(arn),
		Container:   aws.String(containerName),
		Command:     aws.String(command),
		Interactive: aws.Bool(tty),
	})
	if err != nil {
		return -1, err
	}

	if execRes.Session == nil || execRes.Session.SessionId == nil || execRes.Session.StreamUrl == nil || execRes.Session.TokenValue == nil {
		return -1, fmt.Errorf("ECS ExecuteCommand returned incomplete session credentials")
	}

	session := ecsExecSession{
		SessionID:  aws.StringValue(execRes.Session.SessionId),
		StreamURL:  aws.StringValue(execRes.Session.StreamUrl),
		TokenValue: aws.StringValue(execRes.Session.TokenValue),
		Region:     p.Region,
	}

	data, err := json.Marshal(session)
	if err != nil {
		return -1, err
	}

	if _, err := rw.Write(append([]byte{ecsExecSessionByte}, data...)); err != nil {
		return -1, err
	}

	return 0, nil
}

// ProcessGet returns the specified process for an app
func (p *Provider) ProcessGet(app, pid string) (*structs.Process, error) {
	log := Logger.At("ProcessGet").Namespace("app=%q pid=%s", app, pid).Start()

	tasks, err := p.appOneOffTasks(app)
	if err != nil {
		return nil, log.Error(err)
	}

	ps, err := p.processWithPid(tasks, pid)
	if err != nil {
		return nil, log.Error(err)
	}

	if ps == nil {
		tasks, _, err = p.appServiceTasks(app)
		if err != nil {
			return nil, log.Error(err)
		}

		ps, err = p.processWithPid(tasks, pid)
		if err != nil {
			return nil, log.Error(err)
		}
	}

	if ps == nil {
		return nil, log.Error(errorNotFound(fmt.Sprintf("process not found: %s", pid)))
	}

	return ps, nil
}

func (p *Provider) processWithPid(tasks []string, pid string) (*structs.Process, error) {
	for _, t := range tasks {
		if strings.HasSuffix(t, pid) {
			pss, err := p.taskProcesses([]string{t})
			if err != nil {
				return nil, err
			}

			if len(pss) > 0 {
				return &pss[0], nil
			}
		}
	}

	return nil, nil
}

// ProcessList returns a list of processes for an app
func (p *Provider) ProcessList(app string, opts structs.ProcessListOptions) (structs.Processes, error) {
	log := Logger.At("ProcessList").Namespace("app=%q", app).Start()

	tasks, services, err := p.appServiceTasks(app)
	if err != nil {
		return nil, log.Error(err)
	}

	otasks, err := p.appOneOffTasks(app)
	if err != nil {
		return nil, log.Error(err)
	}

	ps, err := p.taskProcesses(append(tasks, otasks...))
	if err != nil {
		return nil, log.Error(err)
	}

	if opts.Service != nil {
		pss := structs.Processes{}

		for _, p := range ps {
			if p.Name == *opts.Service {
				pss = append(pss, p)
			}
		}

		ps = pss
	}

	taskDefMap := map[string]bool{}
	for i := range ps {
		ps[i].App = app
		taskDefMap[ps[i].TaskDefinition] = true
	}

	if len(taskDefMap) == 0 {
		return ps, nil
	}

	ss, err := p.describeServicesByID(services)
	if err != nil {
		log.Logf("error=%q", err)
		return ps, nil
	}

	serviceNames := []string{}
	taskToServiceMap := map[string]string{}
	for _, s := range ss {
		if s.ServiceName != nil && s.TaskDefinition != nil && taskDefMap[*s.TaskDefinition] {
			serviceNames = append(serviceNames, *s.ServiceName)
			taskToServiceMap[*s.TaskDefinition] = *s.ServiceName
		}
	}

	mdqs := p.servicesMetricQueries(serviceNames)
	if len(mdqs) == 0 {
		return ps, nil
	}

	ms, err := p.cloudwatchMetrics(mdqs, structs.MetricsOptions{
		Start: aws.Time(time.Now().Add(-5 * time.Minute)),
	})
	if err != nil {
		return nil, err
	}

	mMap := map[string]structs.Metric{}
	for _, m := range ms {
		mMap[m.Name] = m
	}

	for i := range ps {
		if serviceName, has := taskToServiceMap[ps[i].TaskDefinition]; has {
			if m, has := mMap[serviceMetricsKey("mem", serviceName)]; has && len(m.Values) > 0 {
				// normally there should be one point but if multiple points are fetched, pick the latest one
				// points are sorted in TimestampAscending order
				ps[i].Memory = m.Values[len(m.Values)-1].Average
			}
			if m, has := mMap[serviceMetricsKey("cpu", serviceName)]; has && len(m.Values) > 0 {
				// normally there should be one point but if multiple points are fetched, pick the latest one
				// points are sorted in TimestampAscending order
				ps[i].Cpu = m.Values[len(m.Values)-1].Average
			}
		}
	}

	return ps, nil
}

func (p *Provider) ProcessLogs(app, pid string, opts structs.LogsOptions) (io.ReadCloser, error) {
	return nil, fmt.Errorf("unimplemented")
}

func (p *Provider) stackTasks(stack string) ([]string, []string, error) {
	log := Logger.At("stackTasks").Namespace("stack=%q", stack).Start()

	srs, err := p.listStackResources(stack)
	if err != nil {
		log.Error(err)
		return nil, nil, err
	}

	services := []string{}

	s, err := p.describeStack(stack)
	if err != nil {
		return nil, nil, err
	}

	for k, v := range stackOutputs(s) {
		if strings.HasPrefix(k, "Service") && strings.HasSuffix(k, "Service") {
			services = append(services, v)
		}
	}

	for _, sr := range srs {
		switch *sr.ResourceType {
		case "AWS::ECS::Service", "Custom::ECSService":
			services = append(services, *sr.PhysicalResourceId)
		}
	}

	tasks := []string{}

	for _, s := range services {
		err := p.ecs().ListTasksPages(&ecs.ListTasksInput{
			Cluster:     aws.String(p.Cluster),
			ServiceName: aws.String(s),
		},
			func(page *ecs.ListTasksOutput, lastPage bool) bool {
				for _, arn := range page.TaskArns {
					tasks = append(tasks, *arn)
				}
				return true
			},
		)
		if err != nil {
			log.Error(err)
			return nil, nil, err
		}
	}

	log.Success()
	return tasks, services, nil
}

// appTaskARNs retuns a list of ECS Task (aka process) ARNs that correspond to an app
// This includes one-off processes, build tasks, etc.
func (p *Provider) appTaskARNs(app string) ([]string, error) {
	tasks, _, err := p.appServiceTasks(app)
	if err != nil {
		return nil, err
	}

	otasks, err := p.appOneOffTasks(app)
	if err != nil {
		return nil, err
	}

	return append(tasks, otasks...), nil
}

func (p *Provider) appServiceTasks(app string) ([]string, []string, error) {
	tasks, services, err := p.stackTasks(fmt.Sprintf("%s-%s", p.Rack, app))
	if ae, ok := err.(awserr.Error); ok && ae.Code() == "ValidationError" {
		return nil, nil, errorNotFound(fmt.Sprintf("app not found: %s", app))
	}
	if err != nil {
		return nil, nil, err
	}

	return tasks, services, nil
}

func (p *Provider) appOneOffTasks(app string) ([]string, error) {
	tasks := []string{}

	// list one-off processes
	ores, err := p.ecs().ListTasks(&ecs.ListTasksInput{
		Cluster:   aws.String(p.Cluster),
		StartedBy: aws.String(fmt.Sprintf("convox.%s", app)),
	})
	if err != nil {
		return nil, err
	}

	for _, task := range ores.TaskArns {
		tasks = append(tasks, *task)
	}

	// list build processes
	if p.Cluster != p.BuildCluster {
		ores, err := p.ecs().ListTasks(&ecs.ListTasksInput{
			Cluster:   aws.String(p.BuildCluster),
			StartedBy: aws.String(fmt.Sprintf("convox.%s", app)),
		})
		if err != nil {
			return nil, err
		}

		for _, task := range ores.TaskArns {
			tasks = append(tasks, *task)
		}
	}

	return tasks, nil
}

const describeTasksPageSize = 100

func (p *Provider) taskProcesses(tasks []string) (structs.Processes, error) {
	log := Logger.At("taskProcesses").Namespace("tasks=%q", tasks).Start()

	start := time.Now()

	pss := structs.Processes{}

	for i := 0; i < len(tasks); i += describeTasksPageSize {
		ptasks := []string{}

		if len(tasks) < i+describeTasksPageSize {
			ptasks = append(ptasks, tasks[i:]...)
		} else {
			ptasks = append(ptasks, tasks[i:i+describeTasksPageSize]...)
		}

		psst := structs.Processes{}

		if len(ptasks) == 0 {
			return structs.Processes{}, nil
		}

		iptasks := make([]*string, len(ptasks))

		for i := range ptasks {
			iptasks[i] = &ptasks[i]
		}

		ecsTasks := make([]*ecs.Task, 0, len(iptasks))

		primaryTasks, err := p.fetchTasks(p.Cluster, iptasks)

		if err != nil {
			log.Error(err)
			return nil, err
		}

		for _, task := range primaryTasks {
			ecsTasks = append(ecsTasks, task)
		}

		if p.Cluster != p.BuildCluster {
			buildTasks, err := p.fetchTasks(p.BuildCluster, iptasks)

			if err != nil {
				log.Error(err)
				return nil, err
			}

			for _, task := range buildTasks {
				ecsTasks = append(ecsTasks, task)
			}
		}

		cis, err := p.containerInstances(ecsTasks)
		if err != nil {
			return nil, log.Error(err)
		}

		psch := make(chan structs.Process, len(ecsTasks))
		errch := make(chan error, len(ecsTasks))

		for _, task := range ecsTasks {
			if p.IsTest() {
				p.fetchProcess(task, cis, psch, errch)
			} else {
				go p.fetchProcess(task, cis, psch, errch)
			}
		}

		for i := 0; i < len(ecsTasks); i++ {
			select {
			case <-time.After(30 * time.Second):
				return nil, fmt.Errorf("timeout")
			case err := <-errch:
				return nil, err
			case ps := <-psch:
				psst = append(psst, ps)
			}
		}

		pss = append(pss, psst...)
	}

	instances, fetched, err := p.rackInstances()
	if err != nil {
		return nil, err
	}

	if fetched.Before(start) && missingInstance(pss, instances) {
		if err := cache.Clear("rackInstances", p.Rack); err != nil {
			return nil, err
		}

		instances, _, err = p.rackInstances()
		if err != nil {
			return nil, err
		}
	}

	for i, ps := range pss {
		if inst, ok := instances[ps.Instance]; ok && inst.PrivateIpAddress != nil {
			ps.Host = *inst.PrivateIpAddress
			pss[i] = ps
		}
	}

	sort.Slice(pss, pss.Less)

	log.Success()
	return pss, nil
}

func missingInstance(pss structs.Processes, instances map[string]ec2.Instance) bool {
	for _, ps := range pss {
		if _, ok := instances[ps.Instance]; ps.Instance != "" && !ok {
			return true
		}
	}

	return false
}

func (p *Provider) fetchTasks(cluster string, tasks []*string) ([]*ecs.Task, error) {
	filteredTasks := []*string{}

	for _, task := range tasks {
		if strings.Contains(*task, cluster) {
			filteredTasks = append(filteredTasks, task)
		}
	}

	store := make([]*ecs.Task, 0, len(filteredTasks))

	if len(filteredTasks) > 0 {
		tres, err := p.describeTasks(&ecs.DescribeTasksInput{
			Cluster: aws.String(cluster),
			Tasks:   filteredTasks,
		})

		if err != nil {
			return nil, err
		}
		for _, task := range tres.Tasks {
			store = append(store, task)
		}
	}
	return store, nil
}

// ProcessRun runs a new Process
func (p *Provider) ProcessRun(app, service string, opts structs.ProcessRunOptions) (*structs.Process, error) {
	log := Logger.At("ProcessRun").Namespace("app=%q service=%q", app, service).Start()

	td, err := p.taskDefinitionForRun(app, service, opts)
	if err != nil {
		return nil, log.Error(err)
	}

	req := &ecs.RunTaskInput{
		Cluster:        aws.String(p.Cluster),
		Count:          aws.Int64(1),
		StartedBy:      aws.String(fmt.Sprintf("convox.%s", app)),
		TaskDefinition: aws.String(td),
	}

	if p.ECSExec {
		a, err := p.AppGet(app)
		if err != nil {
			return nil, log.Error(err)
		}
		if a.Tags["Generation"] == "2" {
			req.EnableExecuteCommand = aws.Bool(true)
		}
	}

	if opts.Command != nil {
		cmd := []*string{
			aws.String("sh"),
			aws.String("-c"),
			aws.String(*opts.Command),
		}
		bare := cb(opts.Bare, false)
		var env []*ecs.KeyValuePair
		if bare {
			args, err := shellquote.Split(*opts.Command)
			if err != nil {
				return nil, err
			}
			cmd = make([]*string, len(args))
			for i, a := range args {
				cmd[i] = aws.String(a)
			}
			env = []*ecs.KeyValuePair{
				{Name: aws.String("COMMAND"), Value: aws.String(*opts.Command)},
			}
		}

		req.Overrides = &ecs.TaskOverride{
			ContainerOverrides: []*ecs.ContainerOverride{
				{
					Name:        aws.String(service),
					Command:     cmd,
					Environment: env,
				},
			},
		}
	}

	task, err := p.runTask(req)
	if err != nil {
		return nil, log.Error(err)
	}

	pid := arnToPid(*task.TaskArn)

	var ps *structs.Process

	err = retry(5, 1*time.Second, func() error {
		pss, err := p.taskProcesses([]string{*task.TaskArn})
		if err != nil {
			return err
		}
		if len(pss) == 0 {
			return errorNotFound(fmt.Sprintf("process not found: %s", pid))
		}

		ps = &pss[0]

		return nil
	})
	if err != nil {
		return nil, log.Error(err)
	}

	// wait for eventual consistency
	time.Sleep(3 * time.Second)

	return ps, log.Success()
}

// ProcessStop stops a Process
func (p *Provider) ProcessStop(app, pid string) error {
	log := Logger.At("ProcessStop").Namespace("app=%q pid=%q", app, pid).Start()

	arn, err := p.taskArnFromAppPid(app, pid)
	if err != nil {
		log.Error(err)
		return err
	}

	err = p.stopTaskFromCluster(p.Cluster, arn)
	if err != nil {
		err = p.stopTaskFromCluster(p.BuildCluster, arn)
		if err != nil {
			log.Error(err)
			return err
		}
	}

	log.Success()
	return nil
}

func (p *Provider) stopTaskFromCluster(cluster, arn string) error {
	_, err := p.ecs().StopTask(&ecs.StopTaskInput{
		Cluster: aws.String(cluster),
		Task:    aws.String(arn),
	})

	return err
}

func arnToPid(arn string) string {
	parts := strings.Split(arn, "/")
	id := parts[len(parts)-1]

	if len(id) > 12 {
		id = id[len(id)-12:]
	}

	return id
}

// from https://github.com/docker/docker/blob/master/api/client/stats.go
func calculateCPUPercent(previousCPU, previousSystem uint64, v *docker.Stats) float64 {
	var (
		cpuPercent = 0.0
		// calculate the change for the cpu usage of the container in between readings
		cpuDelta = float64(v.CPUStats.CPUUsage.TotalUsage - previousCPU)
		// calculate the change for the entire system between readings
		systemDelta = float64(v.CPUStats.SystemCPUUsage - previousSystem)
	)

	if systemDelta > 0.0 && cpuDelta > 0.0 {
		cpuPercent = (cpuDelta / systemDelta) * float64(len(v.CPUStats.CPUUsage.PercpuUsage)) * 100.0
	}
	return cpuPercent
}

func commandString(cs []string) string {
	cmd := make([]string, len(cs))

	for i, c := range cs {
		if strings.Contains(c, " ") {
			cmd[i] = fmt.Sprintf("%q", c)
		} else {
			cmd[i] = c
		}
	}

	return strings.Join(cmd, " ")
}

func (p *Provider) containerDefinitionForTask(arn string) (*ecs.ContainerDefinition, error) {
	cd, ok := cache.Get("containerDefinitionForTask", arn).(*ecs.ContainerDefinition)
	if ok {
		return cd, nil
	}

	res, err := p.describeTaskDefinition(&ecs.DescribeTaskDefinitionInput{
		TaskDefinition: aws.String(arn),
	})
	if err != nil {
		return nil, err
	}
	if len(res.TaskDefinition.ContainerDefinitions) < 1 {
		return nil, fmt.Errorf("invalid container definitions for task: %s", arn)
	}

	if !p.SkipCache {
		if err := cache.Set("containerDefinitionForTask", arn, res.TaskDefinition.ContainerDefinitions[0], 10*time.Second); err != nil {
			return nil, err
		}
	}

	return res.TaskDefinition.ContainerDefinitions[0], nil
}

func (p *Provider) containerInstanceCluster(id string) string {
	if (p.Cluster != p.BuildCluster) && (strings.Contains(id, p.BuildCluster)) {
		return p.BuildCluster
	}

	return p.Cluster
}

const describeContainerInstancesPageSize = 100

func (p *Provider) containerInstances(tasks []*ecs.Task) (map[string]*ecs.ContainerInstance, error) {
	cis := map[string]*ecs.ContainerInstance{}
	misses := map[string][]string{}
	seen := map[string]bool{}

	for _, task := range tasks {
		if task.ContainerInstanceArn == nil || seen[*task.ContainerInstanceArn] {
			continue
		}

		id := *task.ContainerInstanceArn
		seen[id] = true

		if ci, ok := cache.Get("containerInstance", id).(*ecs.ContainerInstance); ok {
			cis[id] = ci
			continue
		}

		cluster := p.containerInstanceCluster(id)
		misses[cluster] = append(misses[cluster], id)
	}

	clusters := []string{p.Cluster}
	if p.BuildCluster != p.Cluster {
		clusters = append(clusters, p.BuildCluster)
	}

	for _, cluster := range clusters {
		ids := misses[cluster]
		sort.Strings(ids)

		for i := 0; i < len(ids); i += describeContainerInstancesPageSize {
			res, err := p.describeContainerInstances(&ecs.DescribeContainerInstancesInput{
				Cluster:            aws.String(cluster),
				ContainerInstances: aws.StringSlice(ids[i:min(i+describeContainerInstancesPageSize, len(ids))]),
			})
			if err != nil {
				return nil, err
			}

			for _, ci := range res.ContainerInstances {
				if ci.ContainerInstanceArn == nil {
					continue
				}

				cis[*ci.ContainerInstanceArn] = ci

				if !p.SkipCache {
					if err := cache.Set("containerInstance", *ci.ContainerInstanceArn, ci, 10*time.Second); err != nil {
						return nil, err
					}
				}
			}
		}
	}

	return cis, nil
}

func (p *Provider) containerInstance(id string) (*ecs.ContainerInstance, error) {
	ci, ok := cache.Get("containerInstance", id).(*ecs.ContainerInstance)
	if ok {
		return ci, nil
	}

	cluster := p.containerInstanceCluster(id)

	res, err := p.describeContainerInstances(&ecs.DescribeContainerInstancesInput{
		Cluster:            aws.String(cluster),
		ContainerInstances: []*string{aws.String(id)},
	})
	if err != nil {
		return nil, err
	}

	if len(res.ContainerInstances) != 1 {
		return nil, fmt.Errorf("could not find container instance: %s", id)
	}

	if !p.SkipCache {
		if err := cache.Set("containerInstance", id, res.ContainerInstances[0], 10*time.Second); err != nil {
			return nil, err
		}
	}

	return res.ContainerInstances[0], nil
}

func (p *Provider) describeInstance(id string) (*ec2.Instance, error) {
	v, err := cache.Fetch("describeInstance", id, 10*time.Second, func() (interface{}, bool, error) {
		res, err := p.ec2().DescribeInstances(&ec2.DescribeInstancesInput{
			InstanceIds: []*string{aws.String(id)},
		})
		if err != nil {
			return nil, false, err
		}
		if len(res.Reservations) != 1 || len(res.Reservations[0].Instances) != 1 {
			return nil, false, fmt.Errorf("could not find instance: %s", id)
		}

		return res.Reservations[0].Instances[0], !p.SkipCache, nil
	})
	if err != nil {
		return nil, err
	}

	instance, _ := v.(*ec2.Instance)

	return instance, nil
}

func (p *Provider) describeTaskInner(arn string) (*ecs.Task, error) {
	// Default to the cluster
	cluster := p.Cluster
	// If the task is in the build cluster, use that
	if (p.BuildCluster != p.Cluster) && (strings.Contains(arn, p.BuildCluster)) {
		cluster = p.BuildCluster
	}

	res, err := p.describeTasks(&ecs.DescribeTasksInput{
		Cluster: aws.String(cluster),
		Tasks:   []*string{aws.String(arn)},
	})

	if err != nil {
		return nil, err
	}

	if len(res.Tasks) != 1 {
		return nil, fmt.Errorf("could not fetch process status")
	}

	return res.Tasks[0], nil
}

func (p *Provider) describeTask(arn string) (*ecs.Task, error) {
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		var task *ecs.Task
		task, err = p.describeTaskInner(arn)
		if err != nil {
			time.Sleep((1 << uint(attempt)) * time.Second)
		} else {
			return task, nil
		}
	}
	return nil, err
}

func (p *Provider) fetchProcess(task *ecs.Task, cis map[string]*ecs.ContainerInstance, psch chan structs.Process, errch chan error) {
	if len(task.Containers) < 1 {
		errch <- fmt.Errorf("invalid task: %s", *task.TaskDefinitionArn)
		return
	}

	cd, err := p.containerDefinitionForTask(*task.TaskDefinitionArn)
	if err != nil {
		errch <- err
		return
	}

	env := map[string]string{}
	for _, e := range cd.Environment {
		env[*e.Name] = *e.Value
	}

	for _, o := range task.Overrides.ContainerOverrides {
		for _, p := range o.Environment {
			env[*p.Name] = *p.Value
		}
	}

	labels := map[string]string{}
	for k, v := range cd.DockerLabels {
		labels[k] = *v
	}

	container := task.Containers[0]

	ports := []string{}
	for _, p := range container.NetworkBindings {
		ports = append(ports, fmt.Sprintf("%d:%d", *p.HostPort, *p.ContainerPort))
	}

	ps := structs.Process{
		Id:             arnToPid(*task.TaskArn),
		Name:           *container.Name,
		App:            coalesces(labels["convox.app"], env["APP"]),
		Release:        coalesces(labels["convox.release"], env["RELEASE"]),
		Image:          *cd.Image,
		Ports:          ports,
		Status:         taskStatus(*task.LastStatus),
		TaskDefinition: *task.TaskDefinitionArn,
	}

	if task.ContainerInstanceArn != nil {
		ci, ok := cis[*task.ContainerInstanceArn]
		if !ok {
			errch <- fmt.Errorf("could not find container instance: %s", *task.ContainerInstanceArn)
			return
		}

		ps.Instance = *ci.Ec2InstanceId
	}

	// guard for nil
	if task.StartedAt != nil {
		ps.Started = *task.StartedAt
	}

	if len(cd.Command) > 0 {
		p := make([]string, len(cd.Command))

		for i, c := range cd.Command {
			p[i] = *c
		}

		ps.Command = shellquote.Join(p...)
	}

	if task.StartedBy != nil && *task.StartedBy == fmt.Sprintf("convox.%s", env["APP"]) {
		ps.Command = ""
	}

	if task.Overrides != nil && len(task.Overrides.ContainerOverrides) > 0 {
		for _, co := range task.Overrides.ContainerOverrides {
			if co.Name != nil && *co.Name == *container.Name && co.Command != nil && len(co.Command) == 3 {
				ps.Command = *co.Command[2]
			}
		}
	}

	if env["COMMAND"] != "" {
		ps.Command = env["COMMAND"]
	}

	// TODO: figure out a way to do this less expensively

	// dc, err := p.dockerInstance(ps.Instance)
	// if err != nil {
	//   errch <- err
	//   return
	// }

	// sch := make(chan *docker.Stats, 1)
	// err = dc.Stats(docker.StatsOptions{
	//   ID:     cs[0].ID,
	//   Stats:  sch,
	//   Stream: false,
	// })
	// if err != nil {
	//   fmt.Printf("docker stats error: %s", err)
	//   psch <- ps
	// }

	// stat := <-sch
	// if stat != nil {
	//   pcpu := stat.PreCPUStats.CPUUsage.TotalUsage
	//   psys := stat.PreCPUStats.SystemCPUUsage

	//   ps.CPU = truncate(calculateCPUPercent(pcpu, psys, stat), 4)

	//   if stat.MemoryStats.Limit > 0 {
	//     ps.Memory = truncate(float64(stat.MemoryStats.Usage)/float64(stat.MemoryStats.Limit), 4)
	//   }
	// }

	psch <- ps
}

func (p *Provider) generateTaskDefinition1(app, service string, opts structs.ProcessRunOptions) (*ecs.RegisterTaskDefinitionInput, error) {
	a, err := p.AppGet(app)
	if err != nil {
		return nil, err
	}

	release, err := p.resolveRelease(app, cs(opts.Release, ""))
	if err != nil {
		return nil, err
	}

	r, err := p.ReleaseGet(app, release)
	if err != nil {
		return nil, err
	}

	b, err := p.BuildGet(app, r.Build)
	if err != nil {
		return nil, err
	}

	m, err := manifest1.Load([]byte(r.Manifest))
	if err != nil {
		return nil, err
	}

	s, ok := m.Services[service]
	if !ok {
		return nil, fmt.Errorf("service not found: %s", service)
	}

	srs, err := p.listStackResources(fmt.Sprintf("%s-%s", p.Rack, app))
	if err != nil {
		return nil, err
	}

	sarn := ""
	sn := fmt.Sprintf("Service%s", upperName(service))

	secureEnvRoleName := ""

	for _, sr := range srs {
		if *sr.LogicalResourceId == sn {
			sarn = *sr.PhysicalResourceId
		}
		if *sr.LogicalResourceId == "SecureEnvironmentRole" {
			secureEnvRoleName = *sr.PhysicalResourceId
		}
	}
	if sarn == "" {
		return nil, fmt.Errorf("could not find service: %s", service)
	}
	if secureEnvRoleName == "" && s.UseSecureEnvironment() {
		return nil, fmt.Errorf("cound not find secure environment role for service: %s", service)
	}

	sres, err := p.describeServices(&ecs.DescribeServicesInput{
		Cluster:  aws.String(p.Cluster),
		Services: []*string{aws.String(sarn)},
	})
	if err != nil {
		return nil, err
	}
	if len(sres.Services) != 1 {
		return nil, fmt.Errorf("could not look up service for service: %s", service)
	}

	tres, err := p.describeTaskDefinition(&ecs.DescribeTaskDefinitionInput{
		TaskDefinition: sres.Services[0].TaskDefinition,
	})
	if err != nil {
		return nil, err
	}
	if len(tres.TaskDefinition.ContainerDefinitions) < 1 {
		return nil, fmt.Errorf("could not find container definition for service: %s", service)
	}

	senv := map[string]string{}

	for _, e := range tres.TaskDefinition.ContainerDefinitions[0].Environment {
		senv[*e.Name] = *e.Value
	}

	cd := &ecs.ContainerDefinition{
		DockerLabels: map[string]*string{
			"convox.process.type": aws.String("oneoff"),
			"convox.release":      aws.String(release),
		},
		Essential:         aws.Bool(true),
		Image:             aws.String(fmt.Sprintf("%s.dkr.ecr.%s.amazonaws.com/%s:%s.%s", a.Outputs["RegistryId"], p.Region, a.Outputs["RegistryRepository"], service, r.Build)),
		MemoryReservation: aws.Int64(512),
		Name:              aws.String(service),
		Privileged:        aws.Bool(s.Privileged),
	}

	if len(s.Command.Array) > 0 {
		cd.Command = make([]*string, len(s.Command.Array))
		for i, c := range s.Command.Array {
			cd.Command[i] = aws.String(c)
		}
	} else if s.Command.String != "" {
		cd.Command = []*string{aws.String("sh"), aws.String("-c"), aws.String(s.Command.String)}
	}

	env := map[string]string{}

	base := map[string]string{
		"APP":               app,
		"AWS_REGION":        p.Region,
		"BUILD":             b.Id,
		"BUILD_GIT_SHA":     b.GitSha,
		"BUILD_DESCRIPTION": b.Description,
		"LOG_GROUP":         a.Outputs["LogGroup"],
		"PROCESS":           service,
		"RACK":              p.Rack,
		"RELEASE":           release,
	}

	for k, v := range base {
		env[k] = v
	}

	for _, e := range s.Environment {
		env[e.Name] = e.Value
	}

	settings, err := p.appResource(r.App, "Settings")
	if err != nil {
		return nil, err
	}

	if s.UseSecureEnvironment() {
		env["SECURE_ENVIRONMENT_URL"] = fmt.Sprintf("https://%s.s3.amazonaws.com/releases/%s/env", settings, release)
		env["SECURE_ENVIRONMENT_TYPE"] = "envfile"
		env["SECURE_ENVIRONMENT_KEY"] = p.EncryptionKey
	} else {
		for _, e := range strings.Split(r.Env, "\n") {
			p := strings.SplitN(e, "=", 2)
			if len(p) == 2 {
				env[p[0]] = p[1]
			}
		}
	}

	vars := []string{"SCHEME", "USERNAME", "PASSWORD", "HOST", "PORT", "PATH", "URL"}

	for _, l := range s.Links {
		prefix := strings.Replace(strings.ToUpper(l), "-", "_", -1)

		for _, v := range vars {
			k := fmt.Sprintf("%s_%s", prefix, v)

			lv, ok := senv[k]
			if !ok {
				return nil, fmt.Errorf("could not find link var: %s", k)
			}

			env[k] = lv
		}
	}

	keys := []string{}

	for k := range env {
		keys = append(keys, k)
	}

	sort.Strings(keys)

	for _, k := range keys {
		cd.Environment = append(cd.Environment, &ecs.KeyValuePair{
			Name:  aws.String(k),
			Value: aws.String(env[k]),
		})
	}

	tr := a.Parameters["TaskRole"]

	if secureEnvRoleName != "" && s.UseSecureEnvironment() {
		tr = fmt.Sprintf("convox/%s", secureEnvRoleName)
	}

	req := &ecs.RegisterTaskDefinitionInput{
		ContainerDefinitions: []*ecs.ContainerDefinition{cd},
		Family:               aws.String(fmt.Sprintf("%s-%s-%s", p.Rack, app, service)),
		TaskRoleArn:          &tr,
	}

	for i, mv := range s.MountableVolumes() {
		name := fmt.Sprintf("volume-%d", i)
		host := fmt.Sprintf("/volumes/%s-%s/%s%s", p.Rack, app, service, mv.Host)

		req.Volumes = append(req.Volumes, &ecs.Volume{
			Name: aws.String(name),
			Host: &ecs.HostVolumeProperties{
				SourcePath: aws.String(host),
			},
		})

		req.ContainerDefinitions[0].MountPoints = append(req.ContainerDefinitions[0].MountPoints, &ecs.MountPoint{
			SourceVolume:  aws.String(name),
			ContainerPath: aws.String(mv.Container),
			ReadOnly:      aws.Bool(false),
		})
	}

	return req, nil
}

func (p *Provider) generateTaskDefinition2(app, service string, opts structs.ProcessRunOptions) (*ecs.RegisterTaskDefinitionInput, error) {
	release, err := p.resolveRelease(app, cs(opts.Release, ""))
	if err != nil {
		return nil, err
	}

	r, err := p.ReleaseGet(app, release)
	if err != nil {
		return nil, err
	}

	b, err := p.BuildGet(app, r.Build)
	if err != nil {
		return nil, err
	}

	env := structs.Environment{}

	if err := env.Load([]byte(r.Env)); err != nil {
		return nil, err
	}

	m, err := manifest.Load([]byte(r.Manifest), env)
	if err != nil {
		return nil, err
	}

	s, err := m.Service(service)
	if err != nil {
		return nil, err
	}

	labels := map[string]*string{
		"convox.app":          aws.String(r.App),
		"convox.generation":   aws.String("2"),
		"convox.process.type": aws.String("oneoff"),
		"convox.release":      aws.String(r.Id),
	}

	aid, err := p.accountId()
	if err != nil {
		return nil, err
	}

	reg, err := p.appResource(app, "Registry")
	if err != nil {
		return nil, err
	}

	settings, err := p.appResource(app, "Settings")
	if err != nil {
		return nil, err
	}

	rs, err := p.describeStack(p.Rack)
	if err != nil {
		return nil, err
	}

	ros := stackOutputs(rs)

	as, err := p.describeStack(p.rackStack(r.App))
	if err != nil {
		return nil, err
	}

	aps := stackParameters(as)
	aos := stackOutputs(as)

	senv := s.EnvironmentDefaults()

	for _, l := range s.Links {
		ls, err := m.Service(l)
		if err != nil {
			return nil, err
		}

		host := ros["RouterHost"]

		if ls.Internal {
			host = ros["RouterInternalHost"]
		}

		senv[fmt.Sprintf("%s_URL", strings.Replace(strings.ToUpper(l), "-", "_", -1))] = fmt.Sprintf("https://%s-%s.%s", r.App, l, host)
	}

	if len(s.Resources) > 0 {
		srs, err := p.appResources(r.App)
		if err != nil {
			return nil, err
		}

		for _, r := range s.Resources {
			if sr, ok := srs[fmt.Sprintf("Resource%s", upperName(r))]; ok {
				rs, err := p.describeStack(sr)
				if err != nil {
					return nil, err
				}

				ResourceEnvVariables := map[string]string{"URL": "Url", "NAME": "Name", "HOST": "Host", "PASS": "Pass", "PORT": "Port", "USER": "User"}
				ResourceName := strings.Replace(strings.ToUpper(r), "-", "_", -1)

				for k, v := range ResourceEnvVariables {
					senv[fmt.Sprintf("%s_%s", ResourceName, k)] = stackOutputs(rs)[v]
				}
			}
		}
	}

	senv["AWS_REGION"] = p.Region
	senv["APP"] = r.App
	senv["BUILD"] = b.Id
	senv["BUILD_GIT_SHA"] = b.GitSha
	senv["BUILD_DESCRIPTION"] = b.Description
	senv["CONVOX_ENV_KEY"] = p.EncryptionKey
	senv["CONVOX_ENV_URL"] = fmt.Sprintf("s3://%s/releases/%s/env", settings, release)
	senv["CONVOX_ENV_VARS"] = s.EnvironmentKeys()
	senv["RACK"] = p.Rack
	senv["RELEASE"] = r.Id
	senv["SERVICE"] = service

	if aps["RackUrl"] == "Yes" {
		senv["RACK_URL"] = fmt.Sprintf("https://convox:%s@rack.%s.convox", url.QueryEscape(p.Password), p.Rack)
	}

	var smSecrets []*ecs.Secret
	if aps["SecretsManagerEnv"] == "Yes" {
		smARN, descErr := p.secretsManagerGetARN(p.Rack, r.App)
		if descErr == nil {
			keys := sortedKeys(env)
			smSecrets = make([]*ecs.Secret, 0, len(keys))
			for _, k := range keys {
				smSecrets = append(smSecrets, &ecs.Secret{
					Name:      aws.String(k),
					ValueFrom: aws.String(fmt.Sprintf("%s:%s::", smARN, k)),
				})
			}
			delete(senv, "CONVOX_ENV_KEY")
			delete(senv, "CONVOX_ENV_URL")
			delete(senv, "CONVOX_ENV_VARS")
		} else {
			fmt.Printf("fn=generateTaskDefinition2 level=warn msg=\"secrets manager lookup failed, falling back to S3: %s\"\n", descErr)
		}
	}

	cenv := []*ecs.KeyValuePair{}

	for k, v := range senv {
		cenv = append(cenv, &ecs.KeyValuePair{Name: aws.String(k), Value: aws.String(v)})
	}

	mps := []*ecs.MountPoint{}
	vs := []*ecs.Volume{}

	for i, v := range s.Volumes {
		mps = append(mps, &ecs.MountPoint{
			SourceVolume:  aws.String(fmt.Sprintf("volume-%d", i)),
			ContainerPath: aws.String(volumeTo(v)),
		})

		vs = append(vs, &ecs.Volume{
			Name: aws.String(fmt.Sprintf("volume-%d", i)),
			Host: &ecs.HostVolumeProperties{
				SourcePath: aws.String(volumeFrom(r.App, v)),
			},
		})
	}

	cd := &ecs.ContainerDefinition{
		DockerLabels:      labels,
		Environment:       cenv,
		Essential:         aws.Bool(true),
		Image:             aws.String(fmt.Sprintf("%s.dkr.ecr.%s.amazonaws.com/%s:%s.%s", aid, p.Region, reg, service, r.Build)),
		MemoryReservation: aws.Int64(512),
		MountPoints:       mps,
		Name:              aws.String(service),
		Privileged:        aws.Bool(s.Privileged),
		Secrets:           smSecrets,
	}

	if len(s.Command) > 0 {
		cd.Command = []*string{}

		for _, c := range s.Command {
			cd.Command = append(cd.Command, aws.String(c))
		}
	}

	td, err := p.stackResource(fmt.Sprintf("%s-%s", p.Rack, app), fmt.Sprintf("Service%s", upperName(service)))
	if err != nil {
		return nil, err
	}

	nestedStackID := td.PhysicalResourceId

	describeStackOutput, err := p.cloudformation().DescribeStacks(&cloudformation.DescribeStacksInput{
		StackName: nestedStackID,
	})
	if err != nil {
		return nil, err
	}

	nestedStackName := describeStackOutput.Stacks[0].StackName

	ts, err := p.stackResource(*nestedStackName, "DedicatedRole")
	if err != nil && !strings.Contains(err.Error(), "resource not found") {
		return nil, err
	}

	var taskRoleArn *string
	if ts != nil {
		taskRoleArn = aws.String(fmt.Sprintf("convox/%s", *ts.PhysicalResourceId))
	} else {
		taskRoleArn = aws.String(aos["ServiceRole"])
	}

	req := &ecs.RegisterTaskDefinitionInput{
		ContainerDefinitions: []*ecs.ContainerDefinition{cd},
		Family:               aws.String(fmt.Sprintf("%s-%s-%s", p.Rack, app, service)),
		TaskRoleArn:          taskRoleArn,
		Volumes:              vs,
	}

	if executionRole := aos["ExecutionRole"]; executionRole != "" {
		req.ExecutionRoleArn = aws.String(executionRole)
	}

	return req, nil
}

func (p *Provider) ProcessWait(app, pid string) (int, error) {
	arn, err := p.taskArnFromPid(pid)
	if err != nil {
		return -1, err
	}

	task, err := p.describeTask(arn)
	if err != nil {
		return -1, err
	}

	if task.StoppedReason != nil && strings.HasPrefix(*task.StoppedReason, "exit:") {
		p := strings.Split(*task.StoppedReason, ":")
		if len(p) != 2 {
			return -1, fmt.Errorf("invalid exit code")
		}
		code, err := strconv.Atoi(p[1])
		if err != nil {
			return -1, fmt.Errorf("invalid exit code")
		}
		return code, nil
	}

	if len(task.Containers) < 1 {
		return -1, fmt.Errorf("could not find container for task: %s", arn)
	}

	return int(*task.Containers[0].ExitCode), nil
}

type rackInstanceSet struct {
	instances map[string]ec2.Instance
	started   time.Time
}

func (p *Provider) rackInstances() (map[string]ec2.Instance, time.Time, error) {
	v, err := cache.Fetch("rackInstances", p.Rack, 10*time.Second, func() (interface{}, bool, error) {
		set := rackInstanceSet{instances: map[string]ec2.Instance{}, started: time.Now()}

		req := &ec2.DescribeInstancesInput{
			Filters: []*ec2.Filter{
				&ec2.Filter{
					Name:   aws.String("tag:Rack"),
					Values: []*string{aws.String(p.Rack)},
				},
			},
		}

		err := p.ec2().DescribeInstancesPages(req, func(res *ec2.DescribeInstancesOutput, last bool) bool {
			for _, r := range res.Reservations {
				for _, i := range r.Instances {
					set.instances[*i.InstanceId] = *i
				}
			}
			return true
		})

		return set, !p.SkipCache, err
	})
	if err != nil {
		return nil, time.Time{}, err
	}

	set, _ := v.(rackInstanceSet)

	return set.instances, set.started, nil
}

func (p *Provider) resolveRelease(app, release string) (string, error) {
	if release != "" {
		return release, nil
	}

	a, err := p.AppGet(app)
	if err != nil {
		return "", err
	}
	if a.Release == "" {
		return "", fmt.Errorf("no releases for app: %s", app)
	}

	return a.Release, nil
}

func (p *Provider) runTask(req *ecs.RunTaskInput) (*ecs.Task, error) {
	res, err := p.ecs().RunTask(req)
	switch {
	case err != nil:
		return nil, err
	case len(res.Failures) > 0:
		switch *res.Failures[0].Reason {
		case "RESOURCE:MEMORY":
			return nil, fmt.Errorf("not enough memory available to start process")
		case "RESOURCE:PORTS":
			return nil, fmt.Errorf("no instance with available ports to start process")
		default:
			return nil, fmt.Errorf("could not start build: %s", *res.Failures[0].Reason)
		}
	case len(res.Tasks) != 1 || len(res.Tasks[0].Containers) != 1:
		return nil, fmt.Errorf("could not start process")
	}
	return res.Tasks[0], nil
}

func (p *Provider) stopTask(arn string, reason string) error {
	_, err := p.ecs().StopTask(&ecs.StopTaskInput{
		Cluster: aws.String(p.Cluster),
		Reason:  aws.String(reason),
		Task:    aws.String(arn),
	})
	if err != nil {
		return err
	}

	for {
		res, err := p.describeTask(arn)
		if err != nil {
			return err
		}

		if res.StoppedReason != nil || (res.DesiredStatus != nil && *res.DesiredStatus == "STOPPED") {
			break
		}

		time.Sleep(250 * time.Millisecond)
	}

	return nil
}

func (p *Provider) taskArnFromAppPid(app, pid string) (string, error) {
	tasks, err := p.appTaskARNs(app)
	if err != nil {
		return "", err
	}

	for _, t := range tasks {
		if strings.HasSuffix(t, pid) {
			return t, nil
		}
	}

	return "", fmt.Errorf("could not find process")
}

func (p *Provider) taskArnFromPid(pid string) (string, error) {
	running, err := p.tasksByStatus("RUNNING")
	if err != nil {
		return "", err
	}

	stopped, err := p.tasksByStatus("STOPPED")
	if err != nil {
		return "", err
	}

	tasks := append(running, stopped...)

	for _, arn := range tasks {
		if arnToPid(arn) == pid {
			return arn, nil
		}
	}

	return "", fmt.Errorf("could not find process")
}

func (p *Provider) tasksByStatus(status string) ([]string, error) {
	req := &ecs.ListTasksInput{
		Cluster:       aws.String(p.Cluster),
		DesiredStatus: aws.String(status),
	}

	tasks := []string{}

	for {
		res, err := p.ecs().ListTasks(req)
		if err != nil {
			return nil, err
		}

		for _, arn := range res.TaskArns {
			tasks = append(tasks, *arn)
		}

		if res.NextToken == nil {
			break
		}

		req.NextToken = res.NextToken
	}

	return tasks, nil
}

func (p *Provider) taskDefinitionsForPrefix(prefix string) ([]string, error) {
	tds := []string{}

	for {
		res, err := p.ecs().ListTaskDefinitions(&ecs.ListTaskDefinitionsInput{
			FamilyPrefix: aws.String(prefix),
		})
		if err != nil {
			return nil, err
		}

		for _, td := range res.TaskDefinitionArns {
			tds = append(tds, *td)
		}

		break
	}

	return tds, nil
}

func (p *Provider) taskDefinitionForRun(app, service string, opts structs.ProcessRunOptions) (string, error) {
	release, err := p.resolveRelease(app, cs(opts.Release, ""))
	if err != nil {
		return "", nil
	}

	item, err := p.fetchRelease(app, release)
	if err != nil {
		return "", err
	}

	var tasks map[string]string
	err = json.Unmarshal([]byte(coalesce(item["definitions"], "{}")), &tasks)
	if err != nil {
		return "", err
	}

	if task, ok := tasks[fmt.Sprintf("%s.run", service)]; ok {
		return task, nil
	}

	a, err := p.AppGet(app)
	if err != nil {
		return "", err
	}

	var td *ecs.RegisterTaskDefinitionInput

	switch a.Tags["Generation"] {
	case "2":
		td, err = p.generateTaskDefinition2(app, service, opts)
		if err != nil {
			return "", err
		}
	default:
		td, err = p.generateTaskDefinition1(app, service, opts)
		if err != nil {
			return "", err
		}
	}

	group, err := p.stackResource(p.rackStack(app), "LogGroup")
	if err != nil && !strings.Contains(err.Error(), "resource not found") {
		return "", err
	}

	if err == nil {
		for i := range td.ContainerDefinitions {
			td.ContainerDefinitions[i].LogConfiguration = &ecs.LogConfiguration{
				LogDriver: aws.String("awslogs"),
				Options: map[string]*string{
					"awslogs-group":         aws.String(*group.PhysicalResourceId),
					"awslogs-region":        aws.String(p.Region),
					"awslogs-stream-prefix": aws.String("service"),
				},
			}
		}
	}

	res, err := p.ecs().RegisterTaskDefinition(td)
	if err != nil {
		return "", err
	}

	tasks[fmt.Sprintf("%s.run", service)] = *res.TaskDefinition.TaskDefinitionArn

	jtasks, err := json.Marshal(tasks)
	if err != nil {
		return "", err
	}

	_, err = p.dynamodb().UpdateItem(&dynamodb.UpdateItemInput{
		TableName: aws.String(p.DynamoReleases),
		Key: map[string]*dynamodb.AttributeValue{
			"id": {S: aws.String(release)},
		},
		UpdateExpression: aws.String("set definitions = :definitions"),
		ExpressionAttributeValues: map[string]*dynamodb.AttributeValue{
			":definitions": {S: aws.String(string(jtasks))},
		},
	})
	if err != nil {
		return "", err
	}

	return *res.TaskDefinition.TaskDefinitionArn, nil
}

// truncat a float to a given precision
// ex:  truncate(3.1459, 2) -> 3.14
func truncate(f float64, precision int) float64 {
	p := math.Pow10(precision)
	return float64(int(f*p)) / p
}

var errTaskStartTimeout = errors.New("timeout starting process")

// taskStartTimeout is a variable so tests can shorten it.
var taskStartTimeout = 60 * time.Minute

func (p *Provider) waitForTask(arn string, deadline time.Time) (string, error) {
	tick := time.Tick(1 * time.Second)

	for {
		<-tick

		task, err := p.describeTask(arn)
		if err != nil {
			return "", err
		}

		switch status := *task.LastStatus; status {
		case "RUNNING", "STOPPED":
			return status, nil
		}

		if time.Now().After(deadline) {
			return "", errTaskStartTimeout
		}
	}
}
