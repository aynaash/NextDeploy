package aws

import (
	"encoding/json"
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
	cases := []struct {
		name   string
		legacy map[string]any
		build  func() (string, error)
	}{
		{"trust policy", legacyTrust, iamLambdaTrustPolicyJSON},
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

func testRoleScope() *appRoleScope {
	return &appRoleScope{
		functionName:   "shop-prod",
		region:         "eu-west-1",
		accountID:      "123456789012",
		configStore:    "nextdeploy/apps/shop/prod",
		assetsBucket:   "nextdeploy-shop-prod-assets-123456789012",
		queueName:      "nextdeploy-shop-prod-revalidation.fifo",
		distributionID: "E2ABCDEFGHIJ",
	}
}

// Regression: every app shared nextdeploy-serverless-role, whose policy
// read every nextdeploy/* secret, every nextdeploy-* bucket (deploy zips
// included), every queue, and invalidated any distribution. One app's
// compromised function could read another app's secrets.
func TestIAMScopedPolicyIsPerApp(t *testing.T) {
	t.Parallel()

	got, err := iamScopedAccessPolicyJSON(testRoleScope())
	if err != nil {
		t.Fatal(err)
	}

	want := `{"Statement":[` +
		`{"Action":["s3:GetObject"],"Effect":"Allow","Resource":[` +
		`"arn:aws:s3:::nextdeploy-shop-prod-assets-123456789012/_next/static/*",` +
		`"arn:aws:s3:::nextdeploy-shop-prod-assets-123456789012/isr-tag-map.json"]},` +
		`{"Action":["secretsmanager:GetSecretValue","secretsmanager:DescribeSecret"],"Effect":"Allow",` +
		`"Resource":"arn:aws:secretsmanager:eu-west-1:123456789012:secret:nextdeploy/apps/shop/prod-??????"},` +
		`{"Action":["sqs:ReceiveMessage","sqs:DeleteMessage","sqs:GetQueueAttributes","sqs:SendMessage"],` +
		`"Effect":"Allow","Resource":"arn:aws:sqs:eu-west-1:123456789012:nextdeploy-shop-prod-revalidation.fifo"},` +
		`{"Action":["cloudfront:CreateInvalidation"],"Effect":"Allow",` +
		`"Resource":"arn:aws:cloudfront::123456789012:distribution/E2ABCDEFGHIJ"}],"Version":"2012-10-17"}`
	if got != want {
		t.Fatalf("policy\n got %s\nwant %s", got, want)
	}

	for _, wide := range []string{"nextdeploy/*", "nextdeploy-*", `"*"`, "ListBucket", "deploys"} {
		if strings.Contains(got, wide) {
			t.Errorf("policy grants %s", wide)
		}
	}

	scope := testRoleScope()
	scope.queueName, scope.distributionID, scope.region = "", "", ""

	got, err = iamScopedAccessPolicyJSON(scope)
	if err != nil || strings.Contains(got, "sqs:") || strings.Contains(got, "cloudfront:") ||
		!strings.Contains(got, "secretsmanager:*:") {
		t.Fatalf("without queue and distribution: %s, %v", got, err)
	}
}

func TestAppRoleName(t *testing.T) {
	t.Parallel()

	if got := appRoleName("shop-prod"); got != "nextdeploy-shop-prod" {
		t.Errorf("appRoleName = %q", got)
	}

	long := appRoleName(strings.Repeat("a", 70))
	if len(long) != iamMaxRoleNameLength || long == appRoleName(strings.Repeat("a", 71)) {
		t.Errorf("long name %q (%d)", long, len(long))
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
			name:      "missing role is created and a managed policy failure is tolerated",
			getRole:   noSuchEntity,
			create:    iamRoleResponse("CreateRole"),
			attach:    denied,
			put:       iamEmptyResponse("PutRolePolicy"),
			wantErr:   "",
			wantCalls: []string{"GetRole", "CreateRole", "AttachRolePolicy", "PutRolePolicy"},
		},
		{
			// The scoped policy is the role's only grant to the app's
			// resources: without it the functions cannot read their secret.
			name:      "scoped policy failure is fatal",
			getRole:   iamRoleResponse("GetRole"),
			create:    unusedAWSResponse(),
			attach:    iamEmptyResponse("AttachRolePolicy"),
			put:       denied,
			wantErr:   "scoped inline policy",
			wantCalls: []string{"GetRole", "AttachRolePolicy", "PutRolePolicy"},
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

			arn, err := endpoint.provider().ensureExecutionRoleExists(t.Context(), testRoleScope())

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
