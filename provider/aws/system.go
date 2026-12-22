package aws

import (
	"bufio"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/awserr"
	"github.com/aws/aws-sdk-go/service/autoscaling"
	"github.com/aws/aws-sdk-go/service/cloudformation"
	"github.com/aws/aws-sdk-go/service/cloudformation/cloudformationiface"
	"github.com/aws/aws-sdk-go/service/dynamodb"
	"github.com/aws/aws-sdk-go/service/ecs"
	"github.com/aws/aws-sdk-go/service/eventbridge"
	"github.com/aws/aws-sdk-go/service/kms"
	"github.com/aws/aws-sdk-go/service/ssm"
	"github.com/convox/rack/pkg/helpers"
	"github.com/convox/rack/pkg/structs"
	"github.com/fatih/color"
	"github.com/pkg/errors"
	uuid "github.com/satori/go.uuid"
	"golang.org/x/crypto/nacl/secretbox"
	"gopkg.in/cheggaaa/pb.v1"

	cv "github.com/convox/version"
)

const (
	keyLength   = 32
	nonceLength = 24

	ConvoxJwtSsmKeyName = "convox-jwt-key"
	ParameterNameTags   = "Tags"
)

type envelope struct {
	Ciphertext   []byte `json:"c"`
	EncryptedKey []byte `json:"k"`
	Nonce        []byte `json:"n"`
}

func (p *Provider) SystemDecrypt(data []byte) ([]byte, error) {
	var e *envelope

	err := json.Unmarshal(data, &e)
	if err != nil {
		return nil, err
	}

	if len(e.EncryptedKey) == 0 {
		return nil, fmt.Errorf("invalid ciphertext")
	}

	res, err := p.kms().Decrypt(&kms.DecryptInput{
		CiphertextBlob: e.EncryptedKey,
	})
	if err != nil {
		return nil, err
	}

	var key [keyLength]byte
	copy(key[:], res.Plaintext[0:keyLength])

	var nonce [nonceLength]byte
	copy(nonce[:], e.Nonce[0:nonceLength])

	var dec []byte

	dec, ok := secretbox.Open(dec, e.Ciphertext, &nonce, &key)
	if !ok {
		return nil, fmt.Errorf("failed decryption")
	}

	return dec, nil
}

func (p *Provider) SystemEncrypt(data []byte) ([]byte, error) {
	req := &kms.GenerateDataKeyInput{
		KeyId:         aws.String(p.EncryptionKey),
		NumberOfBytes: aws.Int64(keyLength),
	}

	res, err := p.kms().GenerateDataKey(req)
	if err != nil {
		return nil, err
	}

	var key [keyLength]byte
	copy(key[:], res.Plaintext[0:keyLength])

	nres, err := p.kms().GenerateRandom(&kms.GenerateRandomInput{
		NumberOfBytes: aws.Int64(nonceLength),
	})
	if err != nil {
		return nil, err
	}

	var nonce [nonceLength]byte
	copy(nonce[:], nres.Plaintext[0:nonceLength])

	var enc []byte

	enc = secretbox.Seal(enc, data, &nonce, &key)

	e := &envelope{
		Ciphertext:   enc,
		EncryptedKey: res.CiphertextBlob,
		Nonce:        nonce[:],
	}

	return json.Marshal(e)
}

func (p *Provider) SystemGet() (*structs.System, error) {
	log := Logger.At("SystemGet").Start()

	stacks, err := p.describeStacks(&cloudformation.DescribeStacksInput{
		StackName: aws.String(p.Rack),
	})
	if ae, ok := err.(awserr.Error); ok && ae.Code() == "ValidationError" {
		return nil, log.Error(errorNotFound(fmt.Sprintf("%s not found", p.Rack)))
	}
	if err != nil {
		return nil, log.Error(err)
	}
	if len(stacks) != 1 {
		return nil, log.Errorf("could not load stack for app: %s", p.Rack)
	}

	stack := stacks[0]
	status := humanStatus(*stack.StackStatus)
	params := stackParameters(stack)

	count, err := strconv.Atoi(params["InstanceCount"])
	if err != nil {
		return nil, log.Error(err)
	}

	// status precedence: (all other stack statues) > converging > running
	// check if the autoscale group is shuffling instances
	if status == "running" {
		srs, err := p.listStackResources(p.Rack)
		if err != nil {
			return nil, log.Error(err)
		}

		var asgName string
		for _, sr := range srs {
			if *sr.LogicalResourceId == "Instances" {
				asgName = *sr.PhysicalResourceId
				break
			}
		}

		asgres, err := p.autoscaling().DescribeAutoScalingGroups(&autoscaling.DescribeAutoScalingGroupsInput{
			AutoScalingGroupNames: []*string{
				aws.String(asgName),
			},
		})
		if err != nil {
			return nil, log.Error(err)
		}

		if len(asgres.AutoScalingGroups) <= 0 {
			return nil, log.Errorf("scaling group %s was not found", asgName)
		}

		for _, instance := range asgres.AutoScalingGroups[0].Instances {
			if *instance.LifecycleState != "InService" {
				status = "converging"
				break
			}
		}
	}

	outputs := map[string]string{}

	for _, out := range stack.Outputs {
		outputs[*out.OutputKey] = *out.OutputValue
	}

	version := params["Version"]

	if p.Development {
		version = "dev"
	}

	r := &structs.System{
		Count:      count,
		Domain:     outputs["Domain"],
		Name:       p.Rack,
		Outputs:    outputs,
		Parameters: params,
		Provider:   "aws",
		RackDomain: outputs["RackDomain"],
		Region:     p.Region,
		Status:     status,
		Type:       params["InstanceType"],
		Version:    version,
	}

	r.Parameters[ParameterNameTags] = ""
	for k, v := range stackTags(stack) {
		if r.Parameters[ParameterNameTags] != "" {
			r.Parameters[ParameterNameTags] += ","
		}
		r.Parameters[ParameterNameTags] += fmt.Sprintf("%s=%s", k, v)
	}

	log.Success()
	return r, nil
}

func (p *Provider) SystemInstall(w io.Writer, opts structs.SystemInstallOptions) (string, error) {
	name := cs(opts.Name, "convox")

	var version string

	if opts.Version != nil {
		version = *opts.Version
	} else {
		v, err := cv.Latest()
		if err != nil {
			return "", err
		}
		version = v
	}

	if err := helpers.AwsCredentialsLoad(); err != nil {
		return "", err
	}

	template := fmt.Sprintf("https://convox.s3.amazonaws.com/release/%s/rack.json", version)

	password := randomString(30)

	params := map[string]string{
		"Password": password,
		"Version":  version,
	}

	if opts.Id != nil {
		params["ClientId"] = *opts.Id
	}

	var customTags string
	if opts.Parameters != nil {
		customTags = opts.Parameters[ParameterNameTags]
		delete(opts.Parameters, ParameterNameTags)
		for k, v := range opts.Parameters {
			params[k] = v
		}
	}

	tags := map[string]string{
		"System": "convox",
		"Type":   "rack",
	}

	if err := addCustomTags(tags, customTags); err != nil {
		return "", errors.WithStack(err)
	}

	raw := helpers.DefaultBool(opts.Raw, false)

	var bar *pb.ProgressBar

	s, err := helpers.NewSession()
	if err != nil {
		return "", errors.WithStack(err)
	}
	cf := cloudformation.New(s)

	if !raw {
		fmt.Fprintf(w, "Preparing... ")
	}

	err = helpers.CloudformationInstall(cf, name, template, params, tags, func(current, total int) {
		if raw {
			fmt.Fprintf(w, "{ \"stack\": %q, \"current\": %d, \"total\": %d }\n", name, current, total)
			return
		}

		if bar == nil {
			fmt.Fprintf(w, "OK\n")
			bar = pb.New(total)
			bar.Format(" ██  ")
			bar.Output = w
			bar.Prefix("Installing...")
			bar.ShowBar = false
			bar.ShowCounters = false
			bar.ShowTimeLeft = false
			bar.Start()
		}

		bar.Set(current)
	})

	if bar != nil {
		bar.Finish()
	}

	if err != nil {
		return "", err
	}

	dres, err := cf.DescribeStacks(&cloudformation.DescribeStacksInput{
		StackName: aws.String(name),
	})
	if err != nil {
		return "", err
	}
	if len(dres.Stacks) < 1 {
		return "", fmt.Errorf("could not find stack: %s", name)
	}

	outputs := map[string]string{}

	for _, o := range dres.Stacks[0].Outputs {
		outputs[*o.OutputKey] = *o.OutputValue
	}

	ep := fmt.Sprintf("https://convox:%s@%s", url.QueryEscape(password), outputs["Dashboard"])

	if !raw {
		fmt.Fprintf(w, "Starting... ")
	}

	if err := waitForAvailability(ep); err != nil {
		return "", err
	}

	if !raw {
		fmt.Fprintf(w, "OK, %s\n", outputs["Dashboard"])
	}

	return ep, nil
}

func (p *Provider) SystemJwtSignKey() (string, error) {
	s, err := p.ssm().GetParameter(&ssm.GetParameterInput{
		Name:           aws.String(ConvoxJwtSsmKeyName),
		WithDecryption: aws.Bool(true),
	})
	if err != nil && helpers.AwsErrorCode(err) != ssm.ErrCodeParameterNotFound {
		return "", err
	}

	if s == nil || s.Parameter == nil || s.Parameter.Value == nil {
		return p.SystemJwtSignKeyRotate()
	}

	return *s.Parameter.Value, nil
}

func (p *Provider) SystemJwtSignKeyRotate() (string, error) {
	td, err := p.stackResource(p.Rack, "ServiceWebApi")
	if err != nil {
		return "", err
	}

	key, err := p.updateJwtSignKey()
	if err != nil {
		return "", err
	}

	parts := strings.Split(*td.PhysicalResourceId, "/")

	// restart the containers
	_, err = p.ecs().UpdateService(&ecs.UpdateServiceInput{
		Cluster:            &p.Cluster,
		Service:            &parts[len(parts)-1],
		ForceNewDeployment: aws.Bool(true),
	})
	return key, err
}

func (p *Provider) updateJwtSignKey() (string, error) {
	key := base64.StdEncoding.EncodeToString(uuid.NewV4().Bytes())
	_, err := p.ssm().PutParameter(&ssm.PutParameterInput{
		Name:      aws.String(ConvoxJwtSsmKeyName),
		Overwrite: aws.Bool(true),
		Type:      aws.String("SecureString"),
		Value:     aws.String(key),
	})
	return key, err
}

// SystemLogs streams logs for the Rack
func (p *Provider) SystemLogs(opts structs.LogsOptions) (io.ReadCloser, error) {
	group, err := p.rackResource("LogGroup")
	if err != nil {
		return nil, err
	}

	return helpers.CloudWatchLogsSubscribe(p.Context(), p.cloudwatchlogs(), group, "", opts)
}

func (p *Provider) SystemMetrics(opts structs.MetricsOptions) (structs.Metrics, error) {
	ms, err := p.cloudwatchMetrics(p.systemMetricQueries(), opts)
	if err != nil {
		return nil, err
	}

	return ms, nil
}

func (p *Provider) SystemProcesses(opts structs.SystemProcessesOptions) (structs.Processes, error) {
	var tasks, ids []string
	var err error

	all := opts.All != nil && *opts.All

	if all {
		err := p.ecs().ListTasksPages(&ecs.ListTasksInput{
			Cluster: aws.String(p.Cluster),
		}, func(page *ecs.ListTasksOutput, lastPage bool) bool {
			for _, arn := range page.TaskArns {
				tasks = append(tasks, *arn)
			}
			return true
		})
		if err != nil {
			return nil, err
		}
	} else {
		tasks, ids, err = p.stackTasks(p.Rack)
		if err != nil {
			return nil, err
		}
	}

	ps, err := p.taskProcesses(tasks)
	if err != nil {
		return nil, err
	}

	taskDefs := map[string]bool{}
	for i := range ps {
		if ps[i].App == "" {
			ps[i].App = p.Rack
		}

		taskDefs[ps[i].TaskDefinition] = true
	}

	var services ECSServices

	if all {
		services, err = p.clusterServices()
	} else {
		services, err = p.describeServicesByID(ids)
	}
	if err != nil {
		return nil, err
	}

	serviceNames := []string{}
	taskToServiceMap := map[string]string{}
	for _, s := range services {
		if s.ServiceName != nil && s.TaskDefinition != nil && taskDefs[*s.TaskDefinition] {
			serviceNames = append(serviceNames, *s.ServiceName)
			taskToServiceMap[*s.TaskDefinition] = *s.ServiceName
		}
	}

	if len(serviceNames) == 0 {
		return ps, nil
	}

	mdqs := p.servicesMetricQueries(serviceNames)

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
				ps[i].Memory = m.Values[len(m.Values)-1].Average
			}
			if m, has := mMap[serviceMetricsKey("cpu", serviceName)]; has && len(m.Values) > 0 {
				ps[i].Cpu = m.Values[len(m.Values)-1].Average
			}
		}
	}

	return ps, nil
}

// SystemReleases lists the latest releases of the rack
func (p *Provider) SystemReleases() (structs.Releases, error) {
	req := &dynamodb.QueryInput{
		KeyConditions: map[string]*dynamodb.Condition{
			"app": {
				AttributeValueList: []*dynamodb.AttributeValue{
					{S: aws.String(p.Rack)},
				},
				ComparisonOperator: aws.String("EQ"),
			},
		},
		IndexName:        aws.String("app.created"),
		Limit:            aws.Int64(20),
		ScanIndexForward: aws.Bool(false),
		TableName:        aws.String(p.DynamoReleases),
	}

	res, err := p.dynamodb().Query(req)
	if err != nil {
		return nil, err
	}

	releases := make(structs.Releases, len(res.Items))

	for i, item := range res.Items {
		r, err := releaseFromItem(item)
		if err != nil {
			return nil, err
		}

		releases[i] = *r
	}

	return releases, nil
}

func (p *Provider) SystemUninstall(name string, w io.Writer, opts structs.SystemUninstallOptions) error {
	if err := helpers.AwsCredentialsLoad(); err != nil {
		return err
	}

	s, err := helpers.NewSession()
	if err != nil {
		return errors.WithStack(err)
	}
	cf := cloudformation.New(s)

	dres, err := cf.DescribeStacks(&cloudformation.DescribeStacksInput{StackName: aws.String(name)})
	if err != nil {
		return err
	}
	if len(dres.Stacks) < 1 {
		return fmt.Errorf("could not find rack: %s", name)
	}

	if err := validateNLBUninstall(dres.Stacks[0]); err != nil {
		return err
	}

	deps, err := rackDependencies(name)
	if err != nil {
		return err
	}

	fmt.Fprintf(w, "The following stacks will be deleted:\n")

	for _, d := range deps {
		fmt.Fprintf(w, "  %s\n", d)
	}

	if opts.Input != nil && !cb(opts.Force, false) {
		fmt.Fprintf(w, "Delete everything? [y/N]: ")

		answer, err := bufio.NewReader(opts.Input).ReadString('\n')
		if err != nil {
			return err
		}

		if strings.ToLower(strings.TrimSpace(answer)) != "y" {
			return fmt.Errorf("aborting")
		}
	}

	ebService := eventbridge.New(s)
	disableAutoscalerRule(cf, ebService, name, w)

	asgService := autoscaling.New(s)
	for _, d := range deps {
		// Workaround to uninstall v2 racks:
		// ecs services fails to complete the delete unless asg/instances are deleted
		err := cleanAsg(cf, asgService, d)
		if err != nil {
			return err
		}
	}

	// Keep the Stack Uninstalling Process
	for _, d := range deps {
		tres, err := cf.GetTemplate(&cloudformation.GetTemplateInput{StackName: aws.String(d)})
		if alreadyDeleted(err) {
			tres = &cloudformation.GetTemplateOutput{TemplateBody: aws.String("{}")}
		} else if err != nil {
			return err
		}

		fmt.Fprintf(w, color.HiBlueString("Deleting stack: %s\n"), d)

		token := randomString(20)

		_, err = cf.DeleteStack(&cloudformation.DeleteStackInput{
			ClientRequestToken: aws.String(token),
			StackName:          aws.String(d),
		})
		if err != nil && !alreadyDeleted(err) {
			return err
		}

		if err := cloudformationProgress(cf, d, token, []byte(*tres.TemplateBody), w); err != nil {
			return err
		}
	}

	return nil
}

func cleanAsg(cf *cloudformation.CloudFormation, asgservice *autoscaling.AutoScaling, stackName string) error {
	output, err := cf.DescribeStackResources(&cloudformation.DescribeStackResourcesInput{
		StackName: aws.String(stackName),
	})
	if alreadyDeleted(err) {
		return nil
	}
	if err != nil {
		return err
	}

	var asgList []*string
	for _, resource := range output.StackResources {
		if *resource.ResourceType == "AWS::AutoScaling::AutoScalingGroup" && aws.StringValue(resource.PhysicalResourceId) != "" {
			asgList = append(asgList, resource.PhysicalResourceId)
		}
	}

	for _, as := range asgList {
		fmt.Println(*as)
		_, err := asgservice.DeleteAutoScalingGroup(&autoscaling.DeleteAutoScalingGroupInput{
			AutoScalingGroupName: as,
			ForceDelete:          aws.Bool(true),
		})
		if err != nil && !alreadyDeleted(err) {
			return err
		}
	}

	return nil
}

// Termination and deletion protection are also ValidationErrors, so the code alone is not enough.
func alreadyDeleted(err error) bool {
	if awsError(err) != "ValidationError" {
		return false
	}

	return strings.Contains(err.Error(), "does not exist") || strings.Contains(err.Error(), "not found")
}

// disableAutoscalerRule best-effort disables the InstancesAutoscalerEvent
// EventBridge rule defined by the rack stack. Stops the autoscaler Lambda
// from issuing UpdateStack while SystemUninstall is force-deleting ASGs.
//
// Errors are logged to w and swallowed — uninstall should proceed even if the
// rule can't be disabled. Worst case: the caller proceeds without the
// optimization and (for racks pre-dating the Lambda status check) may see
// one UPDATE_ROLLBACK_COMPLETE cycle before cleanAsg completes.
//
// stackName is the rack stack (or any stack); app stacks don't have this
// logical resource, so DescribeStackResource errors and the helper no-ops.
func disableAutoscalerRule(cf *cloudformation.CloudFormation, ev *eventbridge.EventBridge, stackName string, w io.Writer) {
	out, err := cf.DescribeStackResource(&cloudformation.DescribeStackResourceInput{
		StackName:         aws.String(stackName),
		LogicalResourceId: aws.String("InstancesAutoscalerEvent"),
	})
	if err != nil {
		fmt.Fprintf(w, "skip autoscaler disable (%s): %s\n", stackName, err)
		return
	}
	if out.StackResourceDetail == nil || out.StackResourceDetail.PhysicalResourceId == nil {
		return
	}
	ruleName := aws.StringValue(out.StackResourceDetail.PhysicalResourceId)
	if _, err := ev.DisableRule(&eventbridge.DisableRuleInput{Name: aws.String(ruleName)}); err != nil {
		fmt.Fprintf(w, "skip autoscaler disable (%s): %s\n", ruleName, err)
		return
	}
	fmt.Fprintf(w, "disabled autoscaler rule: %s\n", ruleName)
}

func (p *Provider) Sync(name string) error {
	return fmt.Errorf("not supported")
}

var rackTemplateURL = "https://convox.s3.amazonaws.com/release/%s/rack.json"

func (p *Provider) SystemUpdate(opts structs.SystemUpdateOptions) error {
	if err := p.validateNLBParams(opts); err != nil {
		return err
	}

	changes := map[string]string{}
	hasOtherChange := false

	// carry forward values from original custom topic resources
	params := map[string]string{
		"AvailabilityZones": p.AvailabilityZones,
		"KmsKey":            p.CustomEncryptionKey,
		"SshKey":            p.SshKey,
	}

	var customTags string
	if opts.Parameters != nil {
		customTags = opts.Parameters[ParameterNameTags]
		delete(opts.Parameters, ParameterNameTags)
		for k, v := range opts.Parameters {
			params[k] = v
		}
		hasOtherChange = true
	}

	if v, has := params["WhiteList"]; has {
		p.WhiteListSpecified = len(v) > 0
		p.SyncInstancesIpInSecurityGroup()
		hasOtherChange = true
	}

	if opts.Count != nil {
		params["InstanceCount"] = strconv.Itoa(*opts.Count)
		changes["count"] = strconv.Itoa(*opts.Count)
		hasOtherChange = true
	}

	if opts.Type != nil {
		params["InstanceType"] = *opts.Type
		changes["type"] = *opts.Type
		hasOtherChange = true
	}

	var template []byte

	if opts.Version != nil {
		if *opts.Version == "dev" {
			data, err := os.ReadFile("provider/aws/formation/rack.json")
			if err != nil {
				return err
			}

			template = data
		} else {
			res, err := (&http.Client{Timeout: 60 * time.Second}).Get(fmt.Sprintf(rackTemplateURL, *opts.Version))
			if err != nil {
				return err
			}
			defer res.Body.Close()

			data, err := io.ReadAll(res.Body)
			if err != nil {
				return err
			}

			template = data

			params["Version"] = *opts.Version
		}

		changes["version"] = *opts.Version
	}

	if err := p.checkPermissionsBoundaryUpdate(opts, template); err != nil {
		return err
	}

	forcedMigration := false

	// if there is a version update then record it
	if v, ok := changes["version"]; ok {
		if !hasOtherChange {
			rDetails, err := p.SystemGet()
			if err != nil {
				return err
			}

			// check rack already in that version or not
			if rDetails.Version == v {
				retired, err := p.rackHasRetiredAmi()
				if err != nil {
					return err
				}

				if !retired {
					return nil
				}

				forcedMigration = true
			}
		}
		_, err := p.dynamodb().PutItem(&dynamodb.PutItemInput{
			Item: map[string]*dynamodb.AttributeValue{
				"id":      {S: aws.String(v)},
				"app":     {S: aws.String(p.Rack)},
				"created": {S: aws.String(p.createdTime())},
			},
			TableName: aws.String(p.DynamoReleases),
		})
		if err != nil {
			return err
		}
	}

	tags := map[string]string{
		"System": "convox",
		"Type":   "rack",
	}

	if err := addCustomTags(tags, customTags); err != nil {
		return err
	}

	if err := p.updateStack(p.Rack, template, params, tags, ""); err != nil {
		// a migration-forced update changes nothing on stacks whose AMI
		// parameters are unused (custom Ami set)
		if forcedMigration && isNoUpdatesError(err) {
			return nil
		}

		return err
	}

	// notify about the update
	p.EventSend("rack:update", structs.EventSendOptions{Data: changes})

	return nil
}

func addCustomTags(tags map[string]string, customTags string) error {
	if customTags == "" {
		return nil
	}

	for _, v := range strings.Split(customTags, ",") {
		parts := strings.SplitN(v, "=", 2)
		if len(parts) < 2 {
			return fmt.Errorf("invalid Tags parameter. expected format: 'key1=val1,key2=val2'")
		}

		if _, has := tags[parts[0]]; !has {
			tags[parts[0]] = parts[1]
		}
	}
	return nil
}

var cloudformationProgressWait = 2 * time.Second

func cloudformationProgress(cf cloudformationiface.CloudFormationAPI, stack, token string, template []byte, w io.Writer) error {
	var formation struct {
		Resources map[string]interface{}
	}

	if err := json.Unmarshal(template, &formation); err != nil {
		return err
	}

	longest := 0

	for k := range formation.Resources {
		if l := len(k); l > longest {
			longest = l
		}
	}

	if w == nil {
		w = io.Discard
	}

	events := map[string]cloudformation.StackEvent{}
	idle := 0

	for {
		eres, err := cf.DescribeStackEvents(&cloudformation.DescribeStackEventsInput{
			StackName: aws.String(stack),
		})
		if alreadyDeleted(err) {
			return nil
		}
		if err != nil {
			return err
		}

		sort.Slice(eres.StackEvents, func(i, j int) bool { return eres.StackEvents[i].Timestamp.Before(*eres.StackEvents[j].Timestamp) })

		for _, e := range eres.StackEvents {
			if e.ClientRequestToken == nil || *e.ClientRequestToken != token {
				continue
			}

			if _, ok := events[*e.EventId]; !ok {
				line := fmt.Sprintf(fmt.Sprintf("%%-20s  %%-%ds  %%s", longest), *e.ResourceStatus, *e.LogicalResourceId, *e.ResourceType)

				switch *e.ResourceStatus {
				case "CREATE_IN_PROGRESS":
					fmt.Fprintf(w, "%s\n", color.YellowString(line))
				case "CREATE_COMPLETE":
					fmt.Fprintf(w, "%s\n", color.GreenString(line))
				case "CREATE_FAILED", "DELETE_FAILED":
					_, _ = fmt.Fprintf(w, "%s\n  ERROR: %s\n", color.RedString(line), aws.StringValue(e.ResourceStatusReason))
				case "DELETE_IN_PROGRESS", "DELETE_COMPLETE", "ROLLBACK_IN_PROGRESS", "ROLLBACK_COMPLETE":
					fmt.Fprintf(w, "%s\n", color.RedString(line))
				default:
					fmt.Fprintf(w, "%s\n", line)
				}

				events[*e.EventId] = *e
			}
		}

		dres, err := cf.DescribeStacks(&cloudformation.DescribeStacksInput{
			StackName: aws.String(stack),
		})
		if alreadyDeleted(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if len(dres.Stacks) < 1 {
			return fmt.Errorf("could not find stack: %s", stack)
		}

		s := dres.Stacks[0]

		// The first polls can still read the old status, and the rack retries a failed app delete once within 10 seconds.
		idle++
		if strings.HasSuffix(*s.StackStatus, "_IN_PROGRESS") {
			idle = 0
		}
		if idle > 10 {
			return errors.New(strings.TrimSuffix(fmt.Sprintf("uninstall failed: %s: %s: %s", stack, *s.StackStatus, aws.StringValue(s.StackStatusReason)), ": "))
		}

		time.Sleep(cloudformationProgressWait)
	}
}

func rackDependencies(name string) ([]string, error) {
	s, err := helpers.NewSession()
	if err != nil {
		return nil, errors.WithStack(err)
	}
	cf := cloudformation.New(s)

	stacks := []string{}

	req := &cloudformation.DescribeStacksInput{}

	for {
		res, err := cf.DescribeStacks(req)
		if err != nil {
			return nil, err
		}

		for _, s := range res.Stacks {
			// pass on nested stacks
			if s.ParentId != nil {
				continue
			}

			tags := map[string]string{}

			for _, t := range s.Tags {
				tags[*t.Key] = *t.Value
			}

			if tags["Rack"] == name {
				stacks = append(stacks, *s.StackName)
			}
		}

		if res.NextToken == nil {
			break
		}

		req.NextToken = res.NextToken
	}

	stacks = append(stacks, name)

	return stacks, nil
}

func waitForAvailability(url string) error {
	tick := time.Tick(5 * time.Second)
	timeout := time.After(20 * time.Minute)

	c := &http.Client{
		Timeout: 2 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				InsecureSkipVerify: true,
			},
		},
	}

	for {
		select {
		case <-tick:
			if _, err := c.Get(url); err == nil {
				return nil
			}
		case <-timeout:
			return fmt.Errorf("timeout")
		}
	}
}

func (p *Provider) checkPermissionsBoundaryUpdate(opts structs.SystemUpdateOptions, template []byte) error {
	next, setting := opts.Parameters["PermissionsBoundary"]
	upgrading := opts.Version != nil && *opts.Version != p.Version

	if !setting && !upgrading {
		return nil
	}

	current, err := p.stackParameter(p.Rack, "PermissionsBoundary")
	if err != nil && !strings.HasPrefix(err.Error(), "parameter not found") {
		return err
	}

	if setting && next != current {
		if upgrading {
			return fmt.Errorf("set PermissionsBoundary in a separate update")
		}

		bounded, err := p.apiRoleHasBoundary()
		if err != nil {
			return err
		}

		if bounded {
			return fmt.Errorf("remove the permissions boundary from ApiRole first")
		}
	}

	if upgrading && current != "" && template != nil {
		fp, err := formationParameters(template)
		if err != nil {
			return err
		}

		if !fp["PermissionsBoundary"] {
			return fmt.Errorf("clear PermissionsBoundary before moving to a version without it")
		}
	}

	return nil
}
