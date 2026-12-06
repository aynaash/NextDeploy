package aws

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

const testIAMRoleARN = "arn:aws:iam::123456789012:role/nextdeploy-serverless-role"

func iamRoleResponse(operation string) fakeAWSResponse {
	return fakeAWSResponse{
		Status:  http.StatusOK,
		Headers: map[string]string{"Content-Type": "text/xml"},
		Body: `<` + operation + `Response xmlns="https://iam.amazonaws.com/doc/2010-05-08/"><` + operation +
			`Result><Role><Arn>` + testIAMRoleARN + `</Arn><RoleName>nextdeploy-serverless-role</RoleName>` +
			`<Path>/</Path><RoleId>AROA1</RoleId><CreateDate>2024-01-01T00:00:00Z</CreateDate></Role></` +
			operation + `Result></` + operation + `Response>`,
	}
}

func iamEmptyResponse(operation string) fakeAWSResponse {
	return fakeAWSResponse{
		Status:  http.StatusOK,
		Headers: map[string]string{"Content-Type": "text/xml"},
		Body:    `<` + operation + `Response><ResponseMetadata><RequestId>r</RequestId></ResponseMetadata></` + operation + `Response>`,
	}
}

// TestIAMPolicyJSONMatchesLegacyEncoding pins the policy bytes to what the
// previous map[string]any implementation produced.
func TestIAMPolicyJSONMatchesLegacyEncoding(t *testing.T) {
	t.Parallel()

	accountID := "123456789012"

	legacyTrust := map[string]any{
		"Version": "2012-10-17",
		"Statement": []map[string]any{
			{
				"Effect":    "Allow",
				"Principal": map[string]any{"Service": "lambda.amazonaws.com"},
				"Action":    "sts:AssumeRole",
			},
		},
	}
	legacyScoped := map[string]any{
		"Version": "2012-10-17",
		"Statement": []map[string]any{
			{
				"Effect": "Allow",
				"Action": []string{"s3:GetObject", "s3:ListBucket"},
				"Resource": []string{
					"arn:aws:s3:::nextdeploy-*-" + accountID,
					fmt.Sprintf("arn:aws:s3:::nextdeploy-*-%s/*", accountID),
				},
			},
			{
				"Effect":   "Allow",
				"Action":   []string{"secretsmanager:GetSecretValue", "secretsmanager:DescribeSecret"},
				"Resource": fmt.Sprintf("arn:aws:secretsmanager:*:%s:secret:nextdeploy/*", accountID),
			},
			{
				"Effect": "Allow",
				"Action": []string{
					"sqs:ReceiveMessage", "sqs:DeleteMessage", "sqs:GetQueueAttributes", "sqs:SendMessage",
				},
				"Resource": fmt.Sprintf("arn:aws:sqs:*:%s:nextdeploy-*", accountID),
			},
			{
				"Effect":   "Allow",
				"Action":   []string{"cloudfront:CreateInvalidation"},
				"Resource": "*",
			},
		},
	}

	cases := []struct {
		name   string
		legacy map[string]any
		build  func() (string, error)
	}{
		{"trust policy", legacyTrust, iamLambdaTrustPolicyJSON},
		{"scoped policy", legacyScoped, func() (string, error) { return iamScopedAccessPolicyJSON(accountID) }},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			want, err := json.Marshal(testCase.legacy)
			if err != nil {
				t.Fatalf("marshal legacy: %v", err)
			}

			got, err := testCase.build()
			if err != nil {
				t.Fatalf("build policy: %v", err)
			}

			if got != string(want) {
				t.Errorf("policy JSON changed\n got: %s\nwant: %s", got, want)
			}
		})
	}
}

func formValue(t *testing.T, req *fakeAWSRequest, key string) string {
	t.Helper()

	form, err := url.ParseQuery(req.Body)
	if err != nil {
		t.Fatalf("parse form %q: %v", req.Body, err)
	}

	return form.Get(key)
}

func TestEnsureExecutionRoleExists(t *testing.T) {
	t.Parallel()

	noSuchEntity := queryAWSError(http.StatusNotFound, "NoSuchEntity", "role not found")
	denied := queryAWSError(http.StatusForbidden, "AccessDenied", "denied")

	cases := []struct {
		name      string
		getRole   fakeAWSResponse
		create    fakeAWSResponse
		attach    fakeAWSResponse
		put       fakeAWSResponse
		wantErr   string
		wantCalls []string
	}{
		{
			name:      "existing role",
			getRole:   iamRoleResponse("GetRole"),
			create:    unusedAWSResponse(),
			attach:    iamEmptyResponse("AttachRolePolicy"),
			put:       iamEmptyResponse("PutRolePolicy"),
			wantErr:   "",
			wantCalls: []string{"GetRole", "AttachRolePolicy", "PutRolePolicy"},
		},
		{
			name:      "missing role is created and policy failures are tolerated",
			getRole:   noSuchEntity,
			create:    iamRoleResponse("CreateRole"),
			attach:    denied,
			put:       denied,
			wantErr:   "",
			wantCalls: []string{"GetRole", "CreateRole", "AttachRolePolicy", "PutRolePolicy"},
		},
		{
			name:      "get role fails",
			getRole:   denied,
			create:    unusedAWSResponse(),
			attach:    unusedAWSResponse(),
			put:       unusedAWSResponse(),
			wantErr:   "failed to check for IAM role",
			wantCalls: []string{"GetRole"},
		},
		{
			name:      "create role fails",
			getRole:   noSuchEntity,
			create:    denied,
			attach:    unusedAWSResponse(),
			put:       unusedAWSResponse(),
			wantErr:   "failed to create IAM role",
			wantCalls: []string{"GetRole", "CreateRole"},
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			endpoint := newFakeAWSEndpoint(t)
			endpoint.sequence("GetRole", testCase.getRole)
			endpoint.sequence("CreateRole", testCase.create)
			endpoint.sequence("AttachRolePolicy", testCase.attach)
			endpoint.sequence("PutRolePolicy", testCase.put)

			arn, err := endpoint.provider().ensureExecutionRoleExists(t.Context())

			if got := strings.Join(endpoint.keys(), ","); got != strings.Join(testCase.wantCalls, ",") {
				t.Errorf("calls = %s, want %v", got, testCase.wantCalls)
			}

			if testCase.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), testCase.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, testCase.wantErr)
				}

				return
			}

			if err != nil {
				t.Fatalf("ensureExecutionRoleExists: %v", err)
			}

			if arn != testIAMRoleARN {
				t.Errorf("arn = %q, want %q", arn, testIAMRoleARN)
			}

			put := &endpoint.calls("PutRolePolicy")[0]
			if formValue(t, put, "PolicyName") != iamScopedPolicyName ||
				!strings.Contains(formValue(t, put, "PolicyDocument"), "123456789012") {
				t.Errorf("unexpected PutRolePolicy request: %s", put.Body)
			}
		})
	}
}
