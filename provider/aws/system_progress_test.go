package aws

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/awserr"
	"github.com/aws/aws-sdk-go/service/cloudformation"
	"github.com/convox/rack/pkg/helpers"
	mockaws "github.com/convox/rack/pkg/mock/aws"
	"github.com/convox/rack/pkg/options"
	"github.com/convox/rack/pkg/structs"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestCloudformationProgress(t *testing.T) {
	wait := cloudformationProgressWait
	cloudformationProgressWait = 0
	t.Cleanup(func() { cloudformationProgressWait = wait })

	gone := awserr.New("ValidationError", "Stack with id stack1 does not exist", nil)
	expired := awserr.New("ExpiredToken", "The security token included in the request is expired", nil)
	invalid := awserr.New("ValidationError", "1 validation error detected", nil)

	repeat := func(status string, n int) []string {
		s := make([]string, n)
		for i := range s {
			s[i] = status
		}
		return s
	}

	retried := append(append(repeat("DELETE_FAILED", 10), "DELETE_IN_PROGRESS"), repeat("DELETE_FAILED", 10)...)

	for _, tt := range []struct {
		name      string
		statuses  []string
		reason    *string
		eventsErr error
		stacksErr error
		polls     int
		err       string
	}{
		{name: "gone at events", eventsErr: gone},
		{name: "gone at stacks", stacksErr: gone, polls: 1},
		{name: "old status first", statuses: []string{"CREATE_COMPLETE", "ROLLBACK_COMPLETE", "DELETE_IN_PROGRESS"}, stacksErr: gone, polls: 4},
		{name: "failed delete retried", statuses: retried, stacksErr: gone, polls: 22},
		{name: "failed", statuses: repeat("DELETE_FAILED", 20), reason: aws.String("failed to delete: [Vpc]"), polls: 11, err: "uninstall failed: stack1: DELETE_FAILED: failed to delete: [Vpc]"},
		{name: "cancelled on a new stack", statuses: repeat("CREATE_COMPLETE", 20), polls: 11, err: "uninstall failed: stack1: CREATE_COMPLETE"},
		{name: "cancelled on an updated stack", statuses: repeat("UPDATE_COMPLETE", 20), reason: aws.String("Delete canceled"), polls: 11, err: "uninstall failed: stack1: UPDATE_COMPLETE: Delete canceled"},
		{name: "events expired", eventsErr: expired, err: expired.Error()},
		{name: "stacks expired", stacksErr: expired, polls: 1, err: expired.Error()},
		{name: "events invalid", eventsErr: invalid, err: invalid.Error()},
		{name: "stacks invalid", stacksErr: invalid, polls: 1, err: invalid.Error()},
	} {
		t.Run(tt.name, func(t *testing.T) {
			polls := 0

			cf := &mockaws.CloudFormationAPI{}
			cf.On("DescribeStackEvents", mock.Anything).Return(&cloudformation.DescribeStackEventsOutput{}, tt.eventsErr)
			cf.On("DescribeStacks", mock.Anything).Return(func(*cloudformation.DescribeStacksInput) (*cloudformation.DescribeStacksOutput, error) {
				polls++
				if polls > len(tt.statuses) {
					return nil, tt.stacksErr
				}
				return &cloudformation.DescribeStacksOutput{
					Stacks: []*cloudformation.Stack{{StackStatus: aws.String(tt.statuses[polls-1]), StackStatusReason: tt.reason}},
				}, nil
			})

			err := cloudformationProgress(cf, "stack1", "token1", []byte("{}"), io.Discard)

			if tt.err == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tt.err)
			}
			require.Equal(t, tt.polls, polls)
		})
	}
}

func TestCloudformationProgressFailedEvents(t *testing.T) {
	event := func(id, token string, reason *string) *cloudformation.StackEvent {
		return &cloudformation.StackEvent{
			ClientRequestToken:   aws.String(token),
			EventId:              aws.String(id),
			LogicalResourceId:    aws.String(id),
			ResourceStatus:       aws.String("DELETE_FAILED"),
			ResourceStatusReason: reason,
			ResourceType:         aws.String("AWS::EC2::VPC"),
			Timestamp:            aws.Time(time.Now()),
		}
	}

	cf := &mockaws.CloudFormationAPI{}
	cf.On("DescribeStackEvents", mock.Anything).Return(&cloudformation.DescribeStackEventsOutput{
		StackEvents: []*cloudformation.StackEvent{
			event("Vpc", "token1", aws.String("vpc has dependencies")),
			event("NoReason", "token1", nil),
			event("Old", "token0", aws.String("earlier delete")),
		},
	}, nil)
	cf.On("DescribeStacks", mock.Anything).Return(nil, awserr.New("ValidationError", "Stack with id stack1 does not exist", nil))

	var out bytes.Buffer
	require.NoError(t, cloudformationProgress(cf, "stack1", "token1", []byte("{}"), &out))
	require.Contains(t, out.String(), "\n  ERROR: vpc has dependencies\n")
	require.Contains(t, out.String(), "NoReason")
	require.NotContains(t, out.String(), "earlier delete")
}

func TestSystemInstallFailure(t *testing.T) {
	wait := helpers.CloudformationInstallWait
	helpers.CloudformationInstallWait = 0
	t.Cleanup(func() { helpers.CloudformationInstallWait = wait })

	const (
		created  = `<Status>CREATE_COMPLETE</Status><Changes><member><Type>Resource</Type></member><member><Type>Resource</Type></member></Changes>`
		failed   = `<Status>FAILED</Status><StatusReason>bad template</StatusReason><ChangeSetId>arn1</ChangeSetId>`
		progress = `{ "stack": "rack1", "current": 0, "total": 2 }` + "\n"
	)

	for _, tt := range []struct {
		name      string
		exists    bool
		changeSet string
		raw       bool
		out       string
		err       string
	}{
		{name: "stack exists", exists: true, out: `^Preparing\.\.\. $`, err: "AlreadyExistsException: exists"},
		{name: "stack exists raw", exists: true, raw: true, out: `^$`, err: "AlreadyExistsException: exists"},
		{name: "change set", changeSet: failed, out: `^Preparing\.\.\. $`, err: "change set failed: bad template (arn1)"},
		{name: "change set raw", changeSet: failed, raw: true, out: `^$`, err: "change set failed: bad template (arn1)"},
		{name: "rollback", changeSet: created, out: `^Preparing\.\.\. OK\n(\rInstalling\.\.\.[^\n]*)+\n$`, err: "installation failed: ROLLBACK_IN_PROGRESS: failed to create: [Vpc]"},
		{name: "rollback raw", changeSet: created, raw: true, out: "^" + progress + "$", err: "installation failed: ROLLBACK_IN_PROGRESS: failed to create: [Vpc]"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("AWS_ACCESS_KEY_ID", "test-access")
			t.Setenv("AWS_SECRET_ACCESS_KEY", "test-secret")
			t.Setenv("AWS_REGION", "us-test-1")

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				action := r.FormValue("Action")
				result := ""

				switch action {
				case "CreateChangeSet":
					if tt.exists {
						w.WriteHeader(400)
						_, _ = io.WriteString(w, `<ErrorResponse><Error><Code>AlreadyExistsException</Code><Message>exists</Message></Error></ErrorResponse>`)
						return
					}
					result = `<StackId>id1</StackId>`
				case "DescribeChangeSet":
					result = tt.changeSet
				case "DescribeStacks":
					result = `<Stacks><member><StackId>id1</StackId><StackStatus>ROLLBACK_IN_PROGRESS</StackStatus><StackStatusReason>failed to create: [Vpc]</StackStatusReason></member></Stacks>`
				}

				_, _ = fmt.Fprintf(w, `<%[1]sResponse><%[1]sResult>%[2]s</%[1]sResult></%[1]sResponse>`, action, result)
			}))
			t.Cleanup(srv.Close)

			transport := http.DefaultTransport
			http.DefaultTransport = &http.Transport{
				DialTLSContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
				},
			}
			helpers.UseSharedCredentials()
			t.Cleanup(func() {
				http.DefaultTransport = transport
				helpers.UseSharedCredentials()
			})

			var out bytes.Buffer
			p := &Provider{}
			_, err := p.SystemInstall(&out, structs.SystemInstallOptions{
				Name:    options.String("rack1"),
				Raw:     options.Bool(tt.raw),
				Version: options.String("version1"),
			})

			require.ErrorContains(t, err, tt.err)
			require.Regexp(t, tt.out, out.String())
		})
	}
}
