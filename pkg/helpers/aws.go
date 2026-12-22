package helpers

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/awserr"
	"github.com/aws/aws-sdk-go/aws/client"
	"github.com/aws/aws-sdk-go/aws/credentials"
	"github.com/aws/aws-sdk-go/aws/credentials/endpointcreds"
	"github.com/aws/aws-sdk-go/aws/defaults"
	"github.com/aws/aws-sdk-go/aws/request"
	"github.com/aws/aws-sdk-go/aws/session"
	"github.com/aws/aws-sdk-go/service/cloudformation"
	"github.com/aws/aws-sdk-go/service/cloudformation/cloudformationiface"
	"github.com/aws/aws-sdk-go/service/cloudwatchlogs"
	"github.com/aws/aws-sdk-go/service/cloudwatchlogs/cloudwatchlogsiface"
	"github.com/convox/logger"
	"github.com/convox/rack/pkg/structs"
	yaml "gopkg.in/yaml.v2"
)

const (
	MAX_RETRY = 10
)

// CloudformationInstallWait is the time between stack status checks during an install.
var CloudformationInstallWait = 10 * time.Second

func AwsCredentialsLoad() error {
	if os.Getenv("AWS_ACCESS_KEY_ID") == "" {
		if err := exec.Command("which", "aws").Run(); err != nil {
			return fmt.Errorf("unable to find aws executable in path")
		}

		data, err := awscli("iam", "get-account-summary")
		if err != nil {
			lines := strings.Split(strings.TrimSpace(string(data)), "\n")
			return fmt.Errorf("aws cli error: %s", lines[len(lines)-1])
		}

		env, err := setupCredentialsStatic()
		if err != nil {
			return err
		}

		if env["AWS_ACCESS_KEY_ID"] == "" {
			env, err = setupCredentialsRole()
			if err != nil {
				return err
			}
		}

		if env["AWS_ACCESS_KEY_ID"] == "" {
			return fmt.Errorf("unable to load credentials from aws cli")
		}

		for k, v := range env {
			os.Setenv(k, v)
		}
	}

	if os.Getenv("AWS_REGION") == "" {
		os.Setenv("AWS_REGION", "us-east-1")
	}

	return nil
}

func AwsErrorCode(err error) string {
	if ae, ok := err.(awserr.Error); ok {
		return ae.Code()
	}

	return ""
}

func CloudformationDescribe(cf cloudformationiface.CloudFormationAPI, stack string) (*cloudformation.Stack, error) {
	req := &cloudformation.DescribeStacksInput{
		StackName: aws.String(stack),
	}

	res, err := cf.DescribeStacks(req)
	if err != nil {
		return nil, err
	}
	if len(res.Stacks) != 1 {
		return nil, fmt.Errorf("stack not found: %s", stack)
	}

	return res.Stacks[0], nil
}

func CloudformationInstall(cf cloudformationiface.CloudFormationAPI, name, template string, params, tags map[string]string, cb func(int, int)) error {
	req := &cloudformation.CreateChangeSetInput{
		Capabilities:  []*string{aws.String("CAPABILITY_IAM")},
		ChangeSetName: aws.String("init"),
		ChangeSetType: aws.String("CREATE"),
		// ClientRequestToken: aws.String(token),
		Parameters:  []*cloudformation.Parameter{},
		StackName:   aws.String(name),
		Tags:        []*cloudformation.Tag{},
		TemplateURL: aws.String(template),
	}

	for k, v := range params {
		req.Parameters = append(req.Parameters, &cloudformation.Parameter{
			ParameterKey:   aws.String(k),
			ParameterValue: aws.String(v),
		})
	}

	for k, v := range tags {
		req.Tags = append(req.Tags, &cloudformation.Tag{
			Key:   aws.String(k),
			Value: aws.String(v),
		})
	}

	cres, err := cf.CreateChangeSet(req)
	if err != nil {
		return err
	}

	dreq := &cloudformation.DescribeChangeSetInput{
		ChangeSetName: aws.String("init"),
		StackName:     cres.StackId,
	}

	if err := cf.WaitUntilChangeSetCreateComplete(dreq); err != nil {
		if res, derr := cf.DescribeChangeSet(dreq); derr == nil && aws.StringValue(res.Status) == "FAILED" && res.StatusReason != nil {
			return fmt.Errorf("change set failed: %s (%s)", *res.StatusReason, aws.StringValue(res.ChangeSetId))
		}
		return err
	}

	dres, err := cf.DescribeChangeSet(dreq)
	if err != nil {
		return err
	}

	total := len(dres.Changes)

	cb(0, total)

	token, err := RandomString(20)
	if err != nil {
		return err
	}

	ereq := &cloudformation.ExecuteChangeSetInput{
		ChangeSetName:      aws.String("init"),
		ClientRequestToken: aws.String(token),
		StackName:          cres.StackId,
	}

	if _, err := cf.ExecuteChangeSet(ereq); err != nil {
		return err
	}

	for {
		time.Sleep(CloudformationInstallWait)

		res, err := cf.DescribeStacks(&cloudformation.DescribeStacksInput{
			StackName: cres.StackId,
		})
		if err != nil {
			return err
		}
		if len(res.Stacks) != 1 {
			return fmt.Errorf("could not find stack: %s\n", *cres.StackId)
		}

		s := res.Stacks[0]

		switch *s.StackStatus {
		case "CREATE_FAILED", "DELETE_COMPLETE", "DELETE_FAILED", "DELETE_IN_PROGRESS", "ROLLBACK_COMPLETE", "ROLLBACK_FAILED", "ROLLBACK_IN_PROGRESS":
			return cloudformationInstallError(cf, s)
		case "CREATE_COMPLETE":
			return nil
		}

		rres, err := cf.DescribeStackResources(&cloudformation.DescribeStackResourcesInput{
			StackName: aws.String(name),
		})
		if err != nil {
			return err
		}

		current := 0

		for _, r := range rres.StackResources {
			if *r.ResourceStatus == "CREATE_COMPLETE" {
				current += 1
			}
		}

		cb(current, total)
	}

	return nil
}

func cloudformationInstallError(cf cloudformationiface.CloudFormationAPI, s *cloudformation.Stack) error {
	message := strings.TrimSuffix(fmt.Sprintf("installation failed: %s: %s", *s.StackStatus, aws.StringValue(s.StackStatusReason)), ": ")
	failures := []string{}

	// an error here must not hide the status
	_ = cf.DescribeStackEventsPages(&cloudformation.DescribeStackEventsInput{StackName: s.StackId}, func(res *cloudformation.DescribeStackEventsOutput, _ bool) bool {
		for _, e := range res.StackEvents {
			reason := aws.StringValue(e.ResourceStatusReason)
			if strings.HasSuffix(aws.StringValue(e.ResourceStatus), "_FAILED") && reason != "Resource creation cancelled" {
				failures = append(failures, fmt.Sprintf("\n  %s (%s): %s", aws.StringValue(e.LogicalResourceId), aws.StringValue(e.ResourceType), reason))
			}
		}
		return true
	})

	// events are listed newest first
	slices.Reverse(failures)

	return fmt.Errorf("%s%s", message, strings.Join(failures[:min(len(failures), 5)], ""))
}

func CloudformationParameters(template []byte) (map[string]bool, error) {
	var f struct {
		Parameters map[string]interface{} `yaml:"Parameters"`
	}

	if err := yaml.Unmarshal(template, &f); err != nil {
		return nil, err
	}

	ps := map[string]bool{}

	for p := range f.Parameters {
		ps[p] = true
	}

	return ps, nil
}

func CloudformationUninstall(cf cloudformationiface.CloudFormationAPI, stack string) error {
	_, err := cf.DeleteStack(&cloudformation.DeleteStackInput{
		StackName: aws.String(stack),
	})
	if err != nil {
		return err
	}

	req := &cloudformation.DescribeStacksInput{
		StackName: aws.String(stack),
	}

	if err := cf.WaitUntilStackDeleteComplete(req); err != nil {
		return err
	}

	return nil
}

func CloudformationUpdate(cf cloudformationiface.CloudFormationAPI, stack string, template string, changes map[string]string, tags map[string]string, topic string) error {
	req := &cloudformation.UpdateStackInput{
		Capabilities:     []*string{aws.String("CAPABILITY_IAM")},
		NotificationARNs: []*string{aws.String(topic)},
		StackName:        aws.String(stack),
	}

	params := map[string]bool{}
	pexisting := map[string]bool{}

	s, err := CloudformationDescribe(cf, stack)
	if err != nil {
		return err
	}

	for _, p := range s.Parameters {
		pexisting[*p.ParameterKey] = true
	}

	if template == "" {
		req.UsePreviousTemplate = aws.Bool(true)

		for param := range pexisting {
			params[param] = true
		}
	} else {
		req.TemplateURL = aws.String(template)

		res, err := http.Get(template)
		if err != nil {
			return err
		}
		defer res.Body.Close()

		body, err := io.ReadAll(res.Body)
		if err != nil {
			return err
		}

		fp, err := CloudformationParameters(body)
		if err != nil {
			return err
		}

		for p := range fp {
			params[p] = true
		}
	}

	sorted := []string{}

	for param := range params {
		sorted = append(sorted, param)
	}

	// sort params for easier testing
	sort.Strings(sorted)

	for _, param := range sorted {
		if value, ok := changes[param]; ok {
			req.Parameters = append(req.Parameters, &cloudformation.Parameter{
				ParameterKey:   aws.String(param),
				ParameterValue: aws.String(value),
			})
		} else if pexisting[param] {
			req.Parameters = append(req.Parameters, &cloudformation.Parameter{
				ParameterKey:     aws.String(param),
				UsePreviousValue: aws.Bool(true),
			})
		}
	}

	req.Tags = s.Tags

	tks := []string{}

	for key := range tags {
		tks = append(tks, key)
	}

	sort.Strings(tks)

	for _, key := range tks {
		req.Tags = append(req.Tags, &cloudformation.Tag{
			Key:   aws.String(key),
			Value: aws.String(tags[key]),
		})
	}

	if _, err := cf.UpdateStack(req); err != nil {
		return err
	}

	// dreq := &cloudformation.DescribeStacksInput{
	//   StackName: aws.String(stack),
	// }

	// if err := cf.WaitUntilStackUpdateComplete(dreq); err != nil {
	//   return err
	// }

	return nil
}

func CloudWatchLogsSubscribe(ctx context.Context, cw cloudwatchlogsiface.CloudWatchLogsAPI, group, stream string, opts structs.LogsOptions) (io.ReadCloser, error) {
	r, w := io.Pipe()

	go CloudWatchLogsStream(ctx, cw, w, group, stream, opts)

	return r, nil
}

var TimeNow = time.Now // defaults to the real clock

func CloudWatchLogsStream(ctx context.Context, cw cloudwatchlogsiface.CloudWatchLogsAPI, w io.WriteCloser, group, stream string, opts structs.LogsOptions) error {
	defer w.Close()

	req := &cloudwatchlogs.FilterLogEventsInput{
		LogGroupName: aws.String(group),
	}

	if opts.Filter != nil {
		req.FilterPattern = aws.String(*opts.Filter)
	}

	follow := DefaultBool(opts.Follow, true)

	start := TimeNow().UTC().Add(-DefaultDuration(opts.Since, time.Hour)).UnixMilli()

	req.StartTime = aws.Int64(start)

	if stream != "" {
		req.LogStreamNames = []*string{aws.String(stream)}
	} else {
		req.Interleaved = aws.Bool(true)
	}

	seen := map[string]bool{}

	for {
		select {
		case <-ctx.Done():
			return nil
		default:
			// check for closed writer
			if _, err := w.Write([]byte{}); err != nil {
				return err
			}

			res, err := cw.FilterLogEventsWithContext(ctx, req)
			if err != nil {
				switch AwsErrorCode(err) {
				case "ThrottlingException", "ResourceNotFoundException":
					if aws.SleepWithContext(ctx, 3*time.Second) != nil {
						return nil
					}
					continue
				default:
					return err
				}
			}

			es := []*cloudwatchlogs.FilteredLogEvent{}

			for _, e := range res.Events {
				if !seen[*e.EventId] {
					es = append(es, e)
					seen[*e.EventId] = true
				}

				if e.Timestamp != nil && *e.Timestamp > start {
					start = *e.Timestamp
				}
			}

			sort.Slice(es, func(i, j int) bool { return *es[i].Timestamp < *es[j].Timestamp })

			if _, err := writeLogEvents(w, es, opts); err != nil {
				return err
			}

			switch {
			case res.NextToken != nil:
				if aws.SleepWithContext(ctx, 2*time.Second) != nil {
					return nil
				}
			case len(es) == 0:
				if aws.SleepWithContext(ctx, 5*time.Second) != nil {
					return nil
				}
			case follow:
				if aws.SleepWithContext(ctx, 1*time.Second) != nil {
					return nil
				}
			}

			req.NextToken = res.NextToken

			if res.NextToken == nil {
				if !follow {
					return nil
				}

				req.StartTime = aws.Int64(start)
			}
		}
	}
}

func awscli(args ...string) ([]byte, error) {
	return exec.Command("aws", args...).CombinedOutput()
}

func setupCredentialsStatic() (map[string]string, error) {
	rb, err := awscli("configure", "get", "region")
	if err != nil {
		return map[string]string{}, nil
	}

	ab, err := awscli("configure", "get", "aws_access_key_id")
	if err != nil {
		return map[string]string{}, nil
	}

	sb, err := awscli("configure", "get", "aws_secret_access_key")
	if err != nil {
		return map[string]string{}, nil
	}

	env := map[string]string{
		"AWS_REGION":            strings.TrimSpace(string(rb)),
		"AWS_ACCESS_KEY_ID":     strings.TrimSpace(string(ab)),
		"AWS_SECRET_ACCESS_KEY": strings.TrimSpace(string(sb)),
	}

	return env, nil
}

func setupCredentialsRole() (map[string]string, error) {
	rb, err := awscli("configure", "get", "role_arn")
	if err != nil {
		return nil, err
	}

	role := strings.TrimSpace(string(rb))

	if role == "" {
		return map[string]string{}, nil
	}

	data, err := awscli("sts", "assume-role", "--role-arn", role, "--role-session-name", "convox-cli")
	if err != nil {
		return nil, err
	}

	var creds struct {
		Credentials struct {
			AccessKeyID     string `json:"AccessKeyId"`
			SecretAccessKey string
			SessionToken    string
		}
	}

	if err := json.Unmarshal(data, &creds); err != nil {
		return nil, err
	}

	rgb, err := awscli("configure", "get", "region")
	if err != nil {
		return map[string]string{}, nil
	}

	env := map[string]string{
		"AWS_REGION":            strings.TrimSpace(string(rgb)),
		"AWS_ACCESS_KEY_ID":     creds.Credentials.AccessKeyID,
		"AWS_SECRET_ACCESS_KEY": creds.Credentials.SecretAccessKey,
		"AWS_SESSION_TOKEN":     creds.Credentials.SessionToken,
	}

	return env, nil
}

func writeLogEvents(w io.Writer, events []*cloudwatchlogs.FilteredLogEvent, opts structs.LogsOptions) (int64, error) {
	if len(events) == 0 {
		return 0, nil
	}

	// sort.Slice(events, func(i, j int) bool { return *events[i].Timestamp < *events[j].Timestamp })

	latest := int64(0)

	for _, e := range events {
		if *e.Timestamp > latest {
			latest = *e.Timestamp
		}

		prefix := ""

		if DefaultBool(opts.Prefix, false) {
			sec := *e.Timestamp / 1000
			nsec := (*e.Timestamp % 1000) * 1000
			t := time.Unix(sec, nsec).UTC()

			prefix = fmt.Sprintf("%s %s ", t.Format(time.RFC3339), *e.LogStreamName)
		}

		line := fmt.Sprintf("%s%s\n", prefix, *e.Message)

		if _, err := w.Write([]byte(line)); err != nil {
			return 0, err
		}
	}

	return latest, nil
}

func NewSession() (*session.Session, error) {
	config := baseConfig()
	config.Credentials = sessionCredentials
	config.HTTPClient = sessionHTTPClient

	s, err := session.NewSession(config)

	return s, err
}

func baseConfig() *aws.Config {
	config := &aws.Config{
		MaxRetries: aws.Int(MAX_RETRY),
		Retryer:    sessionRetryer,
	}
	if os.Getenv("AWS_REGION") != "" || os.Getenv("AWS_DEFAULT_REGION") != "" {
		region := os.Getenv("AWS_DEFAULT_REGION")
		if region == "" {
			region = os.Getenv("AWS_REGION")
		}

		config.Region = aws.String(region)
	}

	return config
}

var sessionRetryer request.Retryer = client.DefaultRetryer{
	NumMaxRetries:    MAX_RETRY,
	MinRetryDelay:    1 * time.Second,
	MaxRetryDelay:    5 * time.Second,
	MinThrottleDelay: 10 * time.Second,
	MaxThrottleDelay: 60 * time.Second,
}

type loggedRetryer struct {
	client.DefaultRetryer
	log *logger.Logger
}

func (r loggedRetryer) RetryRules(req *request.Request) time.Duration {
	delay := r.DefaultRetryer.RetryRules(req)

	code := ""
	if aerr, ok := req.Error.(awserr.Error); ok {
		code = aerr.Code()
	}

	operation := ""
	if req.Operation != nil {
		operation = req.Operation.Name
	}

	status := 0
	if req.HTTPResponse != nil {
		status = req.HTTPResponse.StatusCode
	}

	r.log.Logf("service=%s operation=%s code=%s status=%d attempt=%d delay=%d",
		req.ClientInfo.ServiceName, operation, code, status, req.RetryCount+1, delay.Milliseconds())

	return delay
}

// UseRequestPathRetries shortens throttle backoff and logs each retry for sessions from NewSession.
func UseRequestPathRetries() {
	sessionRetryer = loggedRetryer{
		DefaultRetryer: client.DefaultRetryer{
			NumMaxRetries:    MAX_RETRY,
			MinRetryDelay:    1 * time.Second,
			MaxRetryDelay:    5 * time.Second,
			MinThrottleDelay: 500 * time.Millisecond,
			MaxThrottleDelay: 5 * time.Second,
		},
		log: logger.New("ns=aws").At("retry"),
	}
}

var (
	sessionCredentials  *credentials.Credentials
	sessionHTTPClient   *http.Client
	streamingHTTPClient *http.Client

	credentialsMaxAge     = 15 * time.Minute
	requestTimeout        = 30 * time.Second
	responseHeaderTimeout = 20 * time.Second
)

// UseSharedCredentials gives sessions from NewSession HTTP clients with request timeouts and, on ECS, one set of task credentials.
func UseSharedCredentials() {
	if t, ok := http.DefaultTransport.(*http.Transport); ok {
		t = t.Clone()
		t.ResponseHeaderTimeout = responseHeaderTimeout

		sessionHTTPClient = &http.Client{Transport: t, Timeout: requestTimeout}
		streamingHTTPClient = &http.Client{Transport: t}
	}

	sessionCredentials = nil

	if os.Getenv("AWS_ACCESS_KEY_ID") != "" {
		return
	}

	cfg := defaults.Config()
	cfg.MergeIn(baseConfig(), &aws.Config{HTTPClient: sessionHTTPClient})

	if p, ok := defaults.RemoteCredProvider(*cfg, defaults.Handlers()).(*endpointcreds.Provider); ok {
		sessionCredentials = credentials.NewCredentials(&agedProvider{Provider: p})
	}
}

// SessionConfig returns the shared credentials and HTTP client for clients not built from NewSession.
func SessionConfig() *aws.Config {
	return &aws.Config{Credentials: sessionCredentials, HTTPClient: sessionHTTPClient}
}

// StreamingHTTPClient returns the shared HTTP client without a request timeout, or nil.
func StreamingHTTPClient() *http.Client {
	return streamingHTTPClient
}

// CredentialsExpireWithin reports whether the shared credentials are known to expire within d.
func CredentialsExpireWithin(d time.Duration) bool {
	if sessionCredentials == nil {
		return false
	}

	at, err := sessionCredentials.ExpiresAt()

	return err == nil && !at.IsZero() && time.Until(at) < d
}

type agedProvider struct {
	*endpointcreds.Provider
	retrieved time.Time
}

func (p *agedProvider) Retrieve() (credentials.Value, error) {
	return p.RetrieveWithContext(aws.BackgroundContext())
}

func (p *agedProvider) RetrieveWithContext(ctx credentials.Context) (credentials.Value, error) {
	v, err := p.Provider.RetrieveWithContext(ctx)
	if err == nil {
		p.retrieved = time.Now()
	}

	return v, err
}

func (p *agedProvider) IsExpired() bool {
	return p.Provider.IsExpired() || time.Since(p.retrieved) >= credentialsMaxAge
}
