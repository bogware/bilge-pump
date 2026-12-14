package kopia

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"

	"github.com/bogware/bilge-pump/internal/config"
)

// Kopia's S3 driver (minio-go) only finds credentials in AWS_* environment
// variables, a web identity token file, the ECS container endpoint and EC2
// instance metadata. It ignores the shared config/credentials files, named
// profiles, IAM Identity Center (SSO) and credential_process, which the
// rest of bilge-pump (and the documentation) support through the AWS SDK default
// chain. Without keys from one of the sources it knows, kopia silently sends
// anonymous requests and fails with "Access Denied".
//
// awsChainCredentials closes that gap: when no explicit keys are configured
// it resolves credentials with the AWS SDK default chain and hands them to
// kopia, unless they come from a source kopia refreshes by itself.

// kopiaNativeSources are AWS SDK credential sources that kopia's own chain
// also reads (and refreshes), so they are left to kopia.
var kopiaNativeSources = []string{
	"EnvConfigCredentials",
	"EC2RoleProvider",
	"EndpointCredentialsProvider",
	"WebIdentityCredentials",
}

// sdkCredentials is the hook used to resolve credentials (replaced in tests).
var sdkCredentials = func(ctx context.Context, c *config.S3Storage) (aws.Credentials, error) {
	var opts []func(*awsconfig.LoadOptions) error
	if c.Region != "" {
		opts = append(opts, awsconfig.WithRegion(c.Region))
	}
	if c.Profile != "" {
		opts = append(opts, awsconfig.WithSharedConfigProfile(c.Profile))
	}
	cfg, err := awsconfig.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return aws.Credentials{}, err
	}
	if cfg.Credentials == nil {
		return aws.Credentials{}, fmt.Errorf("no credentials provider")
	}
	return cfg.Credentials.Retrieve(ctx)
}

// kopiaFindsCredentials reports whether kopia's own chain will find
// credentials without help (environment keys, web identity, ECS).
func kopiaFindsCredentials() bool {
	for _, v := range []string{"AWS_ACCESS_KEY_ID", "AWS_ACCESS_KEY", "AWS_WEB_IDENTITY_TOKEN_FILE",
		"AWS_CONTAINER_CREDENTIALS_RELATIVE_URI", "AWS_CONTAINER_CREDENTIALS_FULL_URI"} {
		if os.Getenv(v) != "" {
			return true
		}
	}
	return false
}

// awsChainCredentials returns credentials for kopia when the destination has
// no explicit keys. ok is false when kopia should use its own chain. A
// non-empty warning is returned for credentials kopia cannot refresh.
func awsChainCredentials(ctx context.Context, c *config.S3Storage) (creds aws.Credentials, ok bool, warning string) {
	// With a role to assume, kopia needs base keys explicitly; otherwise
	// let kopia handle the sources it supports natively.
	if c.RoleARN == "" && c.Profile == "" && kopiaFindsCredentials() {
		return aws.Credentials{}, false, ""
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cr, err := sdkCredentials(ctx, c)
	if err != nil || cr.AccessKeyID == "" {
		if err == nil {
			err = fmt.Errorf("empty credentials")
		}
		return aws.Credentials{}, false, fmt.Sprintf("could not resolve AWS credentials with the default chain (%v); kopia falls back to environment variables and instance/task roles", err)
	}
	if c.RoleARN == "" && c.Profile == "" {
		for _, s := range kopiaNativeSources {
			if strings.HasPrefix(cr.Source, s) {
				return aws.Credentials{}, false, ""
			}
		}
	}
	if cr.CanExpire {
		warning = fmt.Sprintf("AWS credentials from %s are temporary (expire %s) and kopia cannot refresh them; long-running processes should use static keys, environment variables or an instance/task role", sourceName(cr.Source), cr.Expires.UTC().Format(time.RFC3339))
	}
	return cr, true, warning
}

func sourceName(s string) string {
	if i := strings.IndexByte(s, ':'); i >= 0 {
		s = s[:i] // drop file paths
	}
	if s == "" {
		return "the AWS default chain"
	}
	return s
}
