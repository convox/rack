package helpers_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go/aws"
	"github.com/aws/aws-sdk-go/aws/awserr"
	"github.com/aws/aws-sdk-go/aws/request"
	"github.com/aws/aws-sdk-go/service/cloudformation"
	"github.com/aws/aws-sdk-go/service/cloudwatchlogs"
	"github.com/convox/rack/pkg/helpers"
	mockaws "github.com/convox/rack/pkg/mock/aws"
	"github.com/convox/rack/pkg/structs"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestCloudformationDescribe(t *testing.T) {
	cf := &mockaws.CloudFormationAPI{}
	expectStack := &cloudformation.Stack{
		StackId:   aws.String("id1"),
		StackName: aws.String("stack1"),
	}

	cf.On("DescribeStacks", mock.Anything).Return(func(st *cloudformation.DescribeStacksInput) *cloudformation.DescribeStacksOutput {
		require.Equal(t, expectStack.StackName, st.StackName)
		return &cloudformation.DescribeStacksOutput{
			Stacks: []*cloudformation.Stack{
				expectStack,
			},
		}
	}, nil)

	stack, err := helpers.CloudformationDescribe(cf, *expectStack.StackName)
	require.NoError(t, err)
	require.Equal(t, expectStack, stack)
}

func TestCloudformationInstall(t *testing.T) {
	wait := helpers.CloudformationInstallWait
	helpers.CloudformationInstallWait = 0
	defer func() { helpers.CloudformationInstallWait = wait }()

	cf := &mockaws.CloudFormationAPI{}
	expectStack := &cloudformation.Stack{
		StackId:     aws.String("id1"),
		StackName:   aws.String("stack1"),
		StackStatus: aws.String("CREATE_COMPLETE"),
	}

	cf.On("CreateChangeSet", mock.Anything).Return(func(st *cloudformation.CreateChangeSetInput) *cloudformation.CreateChangeSetOutput {
		return &cloudformation.CreateChangeSetOutput{
			StackId: expectStack.StackId,
		}
	}, nil)

	cf.On("WaitUntilChangeSetCreateComplete", mock.Anything).Return(func(in *cloudformation.DescribeChangeSetInput) error {
		require.Equal(t, expectStack.StackId, in.StackName)
		return nil
	})

	cf.On("DescribeChangeSet", mock.Anything).Return(func(in *cloudformation.DescribeChangeSetInput) *cloudformation.DescribeChangeSetOutput {
		require.Equal(t, expectStack.StackId, in.StackName)
		return &cloudformation.DescribeChangeSetOutput{}
	}, nil)

	cf.On("ExecuteChangeSet", mock.Anything).Return(nil, func(in *cloudformation.ExecuteChangeSetInput) error {
		require.Equal(t, expectStack.StackId, in.StackName)
		return nil
	})

	cf.On("DescribeStacks", mock.Anything).Return(&cloudformation.DescribeStacksOutput{
		Stacks: []*cloudformation.Stack{
			expectStack,
		},
	}, nil)

	err := helpers.CloudformationInstall(cf, *expectStack.StackName, "", map[string]string{}, map[string]string{}, func(i1, i2 int) {})
	require.NoError(t, err)
}

func TestCloudformationInstallFailure(t *testing.T) {
	wait := helpers.CloudformationInstallWait
	helpers.CloudformationInstallWait = 0
	defer func() { helpers.CloudformationInstallWait = wait }()

	event := func(id, status, reason string) *cloudformation.StackEvent {
		e := &cloudformation.StackEvent{
			LogicalResourceId: aws.String(id),
			ResourceStatus:    aws.String(status),
			ResourceType:      aws.String("AWS::EC2::Subnet"),
		}
		if reason != "" {
			e.ResourceStatusReason = aws.String(reason)
		}
		return e
	}

	const cancelled = "Resource creation cancelled"

	for _, tt := range []struct {
		name   string
		status string
		reason *string
		pages  [][]*cloudformation.StackEvent
		denied bool
		err    string
	}{
		{
			name:   "failed resource on the last page",
			status: "ROLLBACK_IN_PROGRESS",
			reason: aws.String("The following resource(s) failed to create: [Subnet1]."),
			pages: [][]*cloudformation.StackEvent{
				{event("Subnet1", "DELETE_COMPLETE", ""), event("Gateway", "CREATE_FAILED", cancelled), event("Subnet0", "CREATE_FAILED", cancelled)},
				{event("Subnet1", "CREATE_FAILED", "CIDR conflicts"), event("Vpc", "CREATE_COMPLETE", ""), event("Vpc", "CREATE_IN_PROGRESS", "")},
			},
			err: "installation failed: ROLLBACK_IN_PROGRESS: The following resource(s) failed to create: [Subnet1].\n  Subnet1 (AWS::EC2::Subnet): CIDR conflicts",
		},
		{
			name:   "oldest five",
			status: "ROLLBACK_COMPLETE",
			pages: [][]*cloudformation.StackEvent{
				{event("R7", "CREATE_FAILED", "r7"), event("R6", "CREATE_FAILED", "r6"), event("R5", "CREATE_FAILED", "r5"), event("R4", "CREATE_FAILED", "r4")},
				{event("R3", "CREATE_FAILED", "r3"), event("R2", "CREATE_FAILED", "r2"), event("R1", "CREATE_FAILED", "r1")},
			},
			err: "installation failed: ROLLBACK_COMPLETE\n  R1 (AWS::EC2::Subnet): r1\n  R2 (AWS::EC2::Subnet): r2\n  R3 (AWS::EC2::Subnet): r3\n  R4 (AWS::EC2::Subnet): r4\n  R5 (AWS::EC2::Subnet): r5",
		},
		{
			name:   "no failed resource",
			status: "DELETE_COMPLETE",
			pages:  [][]*cloudformation.StackEvent{{event("Vpc", "DELETE_COMPLETE", "")}},
			err:    "installation failed: DELETE_COMPLETE",
		},
		{
			name:   "events denied",
			status: "ROLLBACK_IN_PROGRESS",
			reason: aws.String("The following resource(s) failed to create: [Subnet1]."),
			denied: true,
			err:    "installation failed: ROLLBACK_IN_PROGRESS: The following resource(s) failed to create: [Subnet1].",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cf := &mockaws.CloudFormationAPI{}
			cf.On("CreateChangeSet", mock.Anything).Return(&cloudformation.CreateChangeSetOutput{StackId: aws.String("id1")}, nil)
			cf.On("WaitUntilChangeSetCreateComplete", mock.Anything).Return(nil)
			cf.On("DescribeChangeSet", mock.Anything).Return(&cloudformation.DescribeChangeSetOutput{}, nil)
			cf.On("ExecuteChangeSet", mock.Anything).Return(nil, nil)
			cf.On("DescribeStacks", mock.Anything).Return(&cloudformation.DescribeStacksOutput{
				Stacks: []*cloudformation.Stack{
					{StackId: aws.String("id1"), StackName: aws.String("stack1"), StackStatus: aws.String(tt.status), StackStatusReason: tt.reason},
				},
			}, nil)
			cf.On("DescribeStackEventsPages", mock.Anything, mock.Anything).Return(func(in *cloudformation.DescribeStackEventsInput, fn func(*cloudformation.DescribeStackEventsOutput, bool) bool) error {
				require.Equal(t, "id1", *in.StackName)
				if tt.denied {
					return awserr.New("AccessDenied", "not authorized", nil)
				}
				for i, events := range tt.pages {
					if !fn(&cloudformation.DescribeStackEventsOutput{StackEvents: events}, i == len(tt.pages)-1) {
						break
					}
				}
				return nil
			})

			err := helpers.CloudformationInstall(cf, "stack1", "", nil, nil, func(int, int) {})
			require.EqualError(t, err, tt.err)
		})
	}
}

func TestCloudformationInstallChangeSetFailure(t *testing.T) {
	waiter := awserr.New("ResourceNotReady", "failed waiting for successful resource state", nil)

	for _, tt := range []struct {
		name string
		res  *cloudformation.DescribeChangeSetOutput
		err  error
		want string
	}{
		{
			name: "failed",
			res:  &cloudformation.DescribeChangeSetOutput{ChangeSetId: aws.String("arn1"), Status: aws.String("FAILED"), StatusReason: aws.String("bad template")},
			want: "change set failed: bad template (arn1)",
		},
		{
			name: "failed without a reason",
			res:  &cloudformation.DescribeChangeSetOutput{Status: aws.String("FAILED")},
			want: waiter.Error(),
		},
		{
			name: "still creating",
			res:  &cloudformation.DescribeChangeSetOutput{Status: aws.String("CREATE_IN_PROGRESS"), StatusReason: aws.String("creating")},
			want: waiter.Error(),
		},
		{
			name: "describe denied",
			err:  awserr.New("AccessDenied", "not authorized", nil),
			want: waiter.Error(),
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cf := &mockaws.CloudFormationAPI{}
			cf.On("CreateChangeSet", mock.Anything).Return(&cloudformation.CreateChangeSetOutput{StackId: aws.String("id1")}, nil)
			cf.On("WaitUntilChangeSetCreateComplete", mock.Anything).Return(waiter)
			cf.On("DescribeChangeSet", mock.Anything).Return(tt.res, tt.err)

			err := helpers.CloudformationInstall(cf, "stack1", "", nil, nil, func(int, int) {})
			require.EqualError(t, err, tt.want)
		})
	}
}

func TestCloudformationParameters(t *testing.T) {
	data := `
Parameters:
  key1: 1
  key2: 2
`
	expect := map[string]bool{
		"key1": true,
		"key2": true,
	}
	got, err := helpers.CloudformationParameters([]byte(data))
	require.NoError(t, err)
	require.Equal(t, expect, got)
}

func TestCloudformationUninstall(t *testing.T) {
	cf := &mockaws.CloudFormationAPI{}
	expectStack := &cloudformation.Stack{
		StackId:     aws.String("id1"),
		StackName:   aws.String("stack1"),
		StackStatus: aws.String("CREATE_COMPLETE"),
	}

	cf.On("DeleteStack", mock.Anything).Return(nil, nil)

	cf.On("WaitUntilStackDeleteComplete", mock.Anything).Return(func(in *cloudformation.DescribeStacksInput) error {
		require.Equal(t, expectStack.StackName, in.StackName)
		return nil
	})

	err := helpers.CloudformationUninstall(cf, *expectStack.StackName)
	require.NoError(t, err)
}

func TestCloudformationUpdate(t *testing.T) {
	cf := &mockaws.CloudFormationAPI{}
	expectStack := &cloudformation.Stack{
		StackId:   aws.String("id1"),
		StackName: aws.String("stack1"),
		Parameters: []*cloudformation.Parameter{
			{
				ParameterKey:   aws.String("param1"),
				ParameterValue: aws.String("old"),
			},
		},
	}

	cf.On("DescribeStacks", mock.Anything).Return(&cloudformation.DescribeStacksOutput{
		Stacks: []*cloudformation.Stack{
			expectStack,
		},
	}, nil)

	cf.On("UpdateStack", mock.Anything).Return(func(in *cloudformation.UpdateStackInput) *cloudformation.UpdateStackOutput {
		require.Equal(t, expectStack.Parameters[0].ParameterKey, in.Parameters[0].ParameterKey)
		require.Equal(t, aws.String("new"), in.Parameters[0].ParameterValue)
		return nil
	}, nil)

	err := helpers.CloudformationUpdate(cf, *expectStack.StackName, "", map[string]string{
		"param1": "new",
	}, map[string]string{}, "")
	require.NoError(t, err)
}

func TestCloudWatchLogsStream(t *testing.T) {
	var calls []time.Time

	cf := &mockaws.CloudWatchLogsAPI{}
	cf.On("FilterLogEventsWithContext", mock.Anything, mock.Anything).Return(func(_ context.Context, in *cloudwatchlogs.FilterLogEventsInput, _ ...request.Option) *cloudwatchlogs.FilterLogEventsOutput {
		calls = append(calls, time.Now())
		return &cloudwatchlogs.FilterLogEventsOutput{
			Events: []*cloudwatchlogs.FilteredLogEvent{
				{
					EventId:       aws.String("id1"),
					IngestionTime: aws.Int64(time.Now().Unix()),
					LogStreamName: aws.String("strm"),
					Message:       aws.String("hello"),
					Timestamp:     aws.Int64(time.Now().Unix()),
				},
			},
		}
	}, nil)

	ctx, cancel := context.WithCancel(context.Background())

	go func() {
		time.Sleep(1500 * time.Millisecond)
		cancel()
	}()

	wc := &myWriteCloser{
		bufio.NewWriter(&bytes.Buffer{}),
	}
	err := helpers.CloudWatchLogsStream(ctx, cf, wc, "grp", "strm", structs.LogsOptions{})
	require.NoError(t, err)
	cf.AssertNumberOfCalls(t, "FilterLogEventsWithContext", 2)
	require.Len(t, calls, 2)
	require.GreaterOrEqual(t, calls[1].Sub(calls[0]), time.Second)
}

func TestCloudWatchLogsStreamNoSince(t *testing.T) {
	now := time.Date(2025, 4, 9, 22, 0, 0, 0, time.UTC)
	oldNow := helpers.TimeNow
	helpers.TimeNow = func() time.Time { return now }
	defer func() { helpers.TimeNow = oldNow }()

	var starts []int64

	cw := &mockaws.CloudWatchLogsAPI{}
	cw.On("FilterLogEventsWithContext", mock.Anything, mock.Anything).Return(func(_ context.Context, in *cloudwatchlogs.FilterLogEventsInput, _ ...request.Option) (*cloudwatchlogs.FilterLogEventsOutput, error) {
		starts = append(starts, aws.Int64Value(in.StartTime))
		if len(starts) == 1 {
			return &cloudwatchlogs.FilterLogEventsOutput{}, nil
		}
		return nil, errors.New("stop")
	})

	wc := &myWriteCloser{
		bufio.NewWriter(&bytes.Buffer{}),
	}
	err := helpers.CloudWatchLogsStream(context.Background(), cw, wc, "grp", "strm", structs.LogsOptions{})
	require.EqualError(t, err, "stop")

	want := now.Add(-1 * time.Hour).UnixMilli()
	require.Equal(t, []int64{want, want}, starts)
}

func TestCloudWatchLogsStreamCancel(t *testing.T) {
	for name, fn := range map[string]func(context.Context) error{
		"wait":     func(context.Context) error { return nil },
		"throttle": func(context.Context) error { return awserr.New("ThrottlingException", "Rate exceeded", nil) },
		"request": func(ctx context.Context) error {
			select {
			case <-ctx.Done():
			case <-time.After(2 * time.Second):
			}
			return awserr.New(request.CanceledErrorCode, "request context canceled", ctx.Err())
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			cw := &mockaws.CloudWatchLogsAPI{}
			cw.On("FilterLogEventsWithContext", mock.Anything, mock.Anything).Return(func(rctx context.Context, _ *cloudwatchlogs.FilterLogEventsInput, _ ...request.Option) (*cloudwatchlogs.FilterLogEventsOutput, error) {
				time.AfterFunc(100*time.Millisecond, cancel)
				if err := fn(rctx); err != nil {
					return nil, err
				}
				return &cloudwatchlogs.FilterLogEventsOutput{}, nil
			})

			wc := &myWriteCloser{
				bufio.NewWriter(&bytes.Buffer{}),
			}

			start := time.Now()
			_ = helpers.CloudWatchLogsStream(ctx, cw, wc, "grp", "strm", structs.LogsOptions{})
			require.Less(t, time.Since(start), time.Second)
			cw.AssertNumberOfCalls(t, "FilterLogEventsWithContext", 1)
		})
	}
}

type myWriteCloser struct {
	*bufio.Writer
}

func (mwc *myWriteCloser) Close() error {
	// Noop
	return nil
}
