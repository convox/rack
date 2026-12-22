package aws_test

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/convox/rack/pkg/helpers"
	"github.com/convox/rack/pkg/options"
	"github.com/convox/rack/pkg/structs"
	"github.com/convox/rack/provider/aws"
	"github.com/stretchr/testify/require"
)

const uninstallApps = `
	<member><StackName>rack1-app2</StackName><StackStatus>DELETE_IN_PROGRESS</StackStatus><Tags><member><Key>Rack</Key><Value>rack1</Value></member></Tags></member>
	<member><StackName>rack1-app1</StackName><StackStatus>DELETE_IN_PROGRESS</StackStatus><Tags><member><Key>Rack</Key><Value>rack1</Value></member></Tags></member>
	<member><StackName>rack2-app1</StackName><StackStatus>CREATE_COMPLETE</StackStatus><Tags><member><Key>Rack</Key><Value>rack2</Value></member></Tags></member>`

const uninstallRack = `<member><StackName>rack1</StackName><StackStatus>UPDATE_COMPLETE</StackStatus></member>`

const uninstallResources = `<StackResources>
	<member><LogicalResourceId>BuildInstances</LogicalResourceId><PhysicalResourceId>asg-build</PhysicalResourceId><ResourceType>AWS::AutoScaling::AutoScalingGroup</ResourceType></member>
	<member><LogicalResourceId>Instances</LogicalResourceId><PhysicalResourceId>asg-main</PhysicalResourceId><ResourceType>AWS::AutoScaling::AutoScalingGroup</ResourceType></member>
	<member><LogicalResourceId>Vpc</LogicalResourceId><PhysicalResourceId>vpc-1</PhysicalResourceId><ResourceType>AWS::EC2::VPC</ResourceType></member>
</StackResources>`

func stubUninstall(t *testing.T, failures map[string]string, rack, resources string) *[]string {
	t.Setenv("AWS_ACCESS_KEY_ID", "test-access")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test-secret")
	t.Setenv("AWS_REGION", "us-test-1")

	deletes := []string{}
	deleted := map[string]bool{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		action, stack := r.FormValue("Action"), r.FormValue("StackName")
		call := action + " " + stack + r.FormValue("AutoScalingGroupName")

		if action == "DeleteStack" || action == "DeleteAutoScalingGroup" {
			deletes = append(deletes, call)
		}

		failure := failures[call]
		if failure == "" && deleted[stack] {
			failure = "ValidationError: Stack with id " + stack + " does not exist"
		}
		if failure != "" {
			code, message, _ := strings.Cut(failure, ": ")
			w.WriteHeader(400)
			_, _ = fmt.Fprintf(w, `<ErrorResponse><Error><Code>%s</Code><Message>%s</Message></Error></ErrorResponse>`, code, message)
			return
		}

		result := ""

		switch call {
		case "DescribeStacks ":
			result = "<Stacks>" + uninstallApps + rack + "</Stacks>"
		case "DescribeStacks rack1":
			result = "<Stacks>" + rack + "</Stacks>"
		case "DescribeStackResources rack1":
			result = resources
		}

		switch action {
		case "GetTemplate":
			result = `<TemplateBody>{"Resources":{"Vpc":{}}}</TemplateBody>`
		case "DeleteStack":
			deleted[stack] = true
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

	return &deletes
}

func TestSystemUninstall(t *testing.T) {
	const (
		missing    = "ValidationError: Stack with id rack1-app1 does not exist"
		missingASG = "ValidationError: AutoScalingGroup name not found - AutoScalingGroup 'asg' not found"
	)

	asgs := []string{"DeleteAutoScalingGroup asg-build", "DeleteAutoScalingGroup asg-main"}
	all := append(append([]string{}, asgs...), "DeleteStack rack1-app2", "DeleteStack rack1-app1", "DeleteStack rack1")

	for _, tt := range []struct {
		name      string
		failures  map[string]string
		resources string
		deletes   []string
		err       string
	}{
		{name: "nothing gone", deletes: all},
		{
			name:     "app stack gone at template",
			failures: map[string]string{"GetTemplate rack1-app1": missing},
			deletes:  all,
		},
		{
			name: "app stack gone",
			failures: map[string]string{
				"DescribeStackResources rack1-app1": missing,
				"GetTemplate rack1-app1":            missing,
				"DeleteStack rack1-app1":            missing,
				"DescribeStackEvents rack1-app1":    missing,
			},
			deletes: all,
		},
		{
			name:     "asgs gone",
			failures: map[string]string{"DeleteAutoScalingGroup asg-build": missingASG, "DeleteAutoScalingGroup asg-main": missingASG},
			deletes:  all,
		},
		{
			name: "asgs never created",
			resources: `<StackResources>
				<member><LogicalResourceId>BuildInstances</LogicalResourceId><ResourceType>AWS::AutoScaling::AutoScalingGroup</ResourceType></member>
				<member><LogicalResourceId>Instances</LogicalResourceId><PhysicalResourceId></PhysicalResourceId><ResourceType>AWS::AutoScaling::AutoScalingGroup</ResourceType></member>
				<member><LogicalResourceId>SpotInstances</LogicalResourceId><PhysicalResourceId>asg-main</PhysicalResourceId><ResourceType>AWS::AutoScaling::AutoScalingGroup</ResourceType></member>
			</StackResources>`,
			deletes: all[1:],
		},
		{
			name:     "asg deletion protection",
			failures: map[string]string{"DeleteAutoScalingGroup asg-main": "ValidationError: deletion protection is enabled"},
			deletes:  asgs,
			err:      "deletion protection is enabled",
		},
		{
			name:     "stack termination protection",
			failures: map[string]string{"DeleteStack rack1-app1": "ValidationError: Stack [rack1-app1] cannot be deleted while TerminationProtection is enabled"},
			deletes:  all[:4],
			err:      "TerminationProtection is enabled",
		},
		{
			name:     "stack resources denied",
			failures: map[string]string{"DescribeStackResources rack1-app1": "AccessDenied: denied"},
			deletes:  []string{},
			err:      "denied",
		},
		{
			name:     "template denied",
			failures: map[string]string{"GetTemplate rack1-app1": "AccessDenied: role does not exist"},
			deletes:  all[:3],
			err:      "AccessDenied",
		},
		{
			name:     "rack missing",
			failures: map[string]string{"DescribeStacks rack1": "ValidationError: Stack with id rack1 does not exist"},
			deletes:  []string{},
			err:      "Stack with id rack1 does not exist",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			deletes := stubUninstall(t, tt.failures, uninstallRack, helpers.CoalesceString(tt.resources, uninstallResources))

			p := &aws.Provider{Region: "us-test-1", SkipCache: true}
			err := p.SystemUninstall("rack1", io.Discard, structs.SystemUninstallOptions{Force: options.Bool(true)})

			if tt.err == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tt.err)
			}
			require.Equal(t, tt.deletes, *deletes)
		})
	}
}

func TestSystemUninstallNLBDeletionProtection(t *testing.T) {
	for _, tt := range []struct {
		name   string
		region string
		status string
		param  string
		value  string
		err    string
	}{
		{name: "public", region: "us-test-1", status: "UPDATE_COMPLETE", param: "NLBDeletionProtection", value: "Yes", err: "current: NLBDeletionProtection=Yes"},
		{name: "internal", region: "us-test-1", status: "UPDATE_COMPLETE", param: "NLBInternalDeletionProtection", value: "Yes", err: "current: NLBInternalDeletionProtection=Yes"},
		{name: "no region in the environment", status: "UPDATE_COMPLETE", param: "NLBDeletionProtection", value: "Yes", err: "current: NLBDeletionProtection=Yes"},
		{name: "off", region: "us-test-1", status: "UPDATE_COMPLETE", param: "NLBDeletionProtection", value: "No"},
		{name: "delete already failed", region: "us-test-1", status: "DELETE_FAILED", param: "NLBDeletionProtection", value: "Yes"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rack := fmt.Sprintf(`<member><StackName>rack1</StackName><StackStatus>%s</StackStatus><Parameters><member><ParameterKey>%s</ParameterKey><ParameterValue>%s</ParameterValue></member></Parameters></member>`, tt.status, tt.param, tt.value)
			deletes := stubUninstall(t, nil, rack, uninstallResources)
			t.Setenv("AWS_REGION", tt.region)

			p := &aws.Provider{Region: tt.region, SkipCache: true}
			err := p.SystemUninstall("rack1", io.Discard, structs.SystemUninstallOptions{Force: options.Bool(true)})

			if tt.err == "" {
				require.NoError(t, err)
				require.Contains(t, *deletes, "DeleteStack rack1")
			} else {
				require.ErrorContains(t, err, tt.err)
				require.Empty(t, *deletes)
			}
		})
	}
}
