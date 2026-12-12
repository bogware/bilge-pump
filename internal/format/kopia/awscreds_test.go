package kopia

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"

	"github.com/bogware/bilge-pump/internal/config"
)

func clearKopiaAWSEnv(t *testing.T) {
	t.Helper()
	for _, v := range []string{"AWS_ACCESS_KEY_ID", "AWS_ACCESS_KEY", "AWS_WEB_IDENTITY_TOKEN_FILE",
		"AWS_CONTAINER_CREDENTIALS_RELATIVE_URI", "AWS_CONTAINER_CREDENTIALS_FULL_URI"} {
		t.Setenv(v, "")
	}
}

func stubSDKCredentials(t *testing.T, cr aws.Credentials, err error) *int {
	t.Helper()
	calls := 0
	prev := sdkCredentials
	sdkCredentials = func(context.Context, *config.S3Storage) (aws.Credentials, error) {
		calls++
		return cr, err
	}
	t.Cleanup(func() { sdkCredentials = prev })
	return &calls
}

func TestAWSChainCredentialsSharedFile(t *testing.T) {
	// Regression: keys in ~/.aws/credentials (or a profile / SSO) were never
	// passed to kopia, which then sent anonymous requests ("Access Denied").
	clearKopiaAWSEnv(t)
	stubSDKCredentials(t, aws.Credentials{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "EXAMPLE", Source: "SharedConfigCredentials: /home/u/.aws/credentials"}, nil)
	cr, ok, warn := awsChainCredentials(context.Background(), &config.S3Storage{Bucket: "b"})
	if !ok || cr.AccessKeyID != "AKIDEXAMPLE" || warn != "" {
		t.Fatalf("got %+v ok=%v warn=%q", cr, ok, warn)
	}
}

func TestAWSChainCredentialsLeavesNativeSourcesToKopia(t *testing.T) {
	clearKopiaAWSEnv(t)
	for _, src := range []string{"EC2RoleProvider", "EndpointCredentialsProvider", "WebIdentityCredentials", "EnvConfigCredentials"} {
		stubSDKCredentials(t, aws.Credentials{AccessKeyID: "AKID", SecretAccessKey: "S", Source: src, CanExpire: true, Expires: time.Now().Add(time.Hour)}, nil)
		if _, ok, warn := awsChainCredentials(context.Background(), &config.S3Storage{Bucket: "b"}); ok || warn != "" {
			t.Errorf("%s: ok=%v warn=%q; want kopia's own (refreshing) chain", src, ok, warn)
		}
	}
	// ...but a role to assume needs explicit base keys.
	stubSDKCredentials(t, aws.Credentials{AccessKeyID: "AKID", SecretAccessKey: "S", Source: "EC2RoleProvider"}, nil)
	if _, ok, _ := awsChainCredentials(context.Background(), &config.S3Storage{Bucket: "b", RoleARN: "arn:aws:iam::111111111111:role/x"}); !ok {
		t.Error("roleArn: base credentials not passed")
	}
}

func TestAWSChainCredentialsEnvShortCircuits(t *testing.T) {
	clearKopiaAWSEnv(t)
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIDEXAMPLE")
	calls := stubSDKCredentials(t, aws.Credentials{}, errors.New("must not be called"))
	if _, ok, warn := awsChainCredentials(context.Background(), &config.S3Storage{Bucket: "b"}); ok || warn != "" || *calls != 0 {
		t.Fatalf("ok=%v warn=%q calls=%d", ok, warn, *calls)
	}
	// A named profile is always resolved through the SDK.
	stubSDKCredentials(t, aws.Credentials{AccessKeyID: "AKIDPROFILE", SecretAccessKey: "S", Source: "SSOProvider", CanExpire: true, Expires: time.Now().Add(time.Hour)}, nil)
	cr, ok, warn := awsChainCredentials(context.Background(), &config.S3Storage{Bucket: "b", Profile: "dev"})
	if !ok || cr.AccessKeyID != "AKIDPROFILE" || !strings.Contains(warn, "temporary") || !strings.Contains(warn, "SSOProvider") {
		t.Fatalf("profile: %+v ok=%v warn=%q", cr, ok, warn)
	}
}

func TestAWSChainCredentialsFailureWarns(t *testing.T) {
	clearKopiaAWSEnv(t)
	stubSDKCredentials(t, aws.Credentials{}, errors.New("no credentials"))
	if _, ok, warn := awsChainCredentials(context.Background(), &config.S3Storage{Bucket: "b"}); ok || !strings.Contains(warn, "no credentials") {
		t.Fatalf("ok=%v warn=%q", ok, warn)
	}
}
