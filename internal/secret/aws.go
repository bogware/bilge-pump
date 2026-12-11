package secret

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/secretsmanager"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
)

// awsSession lazily loads the default AWS configuration (environment, shared
// config, web identity, ECS task role, IMDS). Endpoints can be overridden
// with AWS_ENDPOINT_URL_SECRETS_MANAGER / AWS_ENDPOINT_URL_SSM.
type awsSession struct {
	once sync.Once
	cfg  aws.Config
	err  error
}

func (s *awsSession) config(ctx context.Context) (aws.Config, error) {
	s.once.Do(func() {
		s.cfg, s.err = awsconfig.LoadDefaultConfig(ctx)
		if s.err != nil {
			s.err = fmt.Errorf("loading AWS configuration: %w", s.err)
		}
	})
	return s.cfg, s.err
}

// regionFromARN returns the region embedded in an ARN, if any.
func regionFromARN(id string) string {
	if !strings.HasPrefix(id, "arn:") {
		return ""
	}
	parts := strings.SplitN(id, ":", 6)
	if len(parts) < 6 {
		return ""
	}
	return parts[3]
}

// awsSMBackend resolves "aws-sm:secret-id[#json-field]".
type awsSMBackend struct{ s *awsSession }

func (b *awsSMBackend) Resolve(ctx context.Context, v string) (string, error) {
	id, field := v, ""
	if i := strings.LastIndex(v, "#"); i >= 0 {
		id, field = v[:i], v[i+1:]
	}
	if id == "" {
		return "", errors.New("aws-sm reference must look like aws-sm:secret-id[#field]")
	}
	cfg, err := b.s.config(ctx)
	if err != nil {
		return "", err
	}
	c := secretsmanager.NewFromConfig(cfg, func(o *secretsmanager.Options) {
		if r := regionFromARN(id); r != "" {
			o.Region = r
		}
	})
	out, err := c.GetSecretValue(ctx, &secretsmanager.GetSecretValueInput{SecretId: aws.String(id)})
	if err != nil {
		return "", fmt.Errorf("aws secrets manager: %w", err)
	}
	var val string
	switch {
	case out.SecretString != nil:
		val = *out.SecretString
	case out.SecretBinary != nil:
		val = string(out.SecretBinary)
	default:
		return "", errors.New("aws secrets manager returned an empty secret")
	}
	if field == "" {
		return val, nil
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(val), &m); err != nil {
		return "", fmt.Errorf("secret is not a JSON object; cannot select field %q", field)
	}
	f, ok := m[field]
	if !ok {
		return "", fmt.Errorf("secret has no field %q", field)
	}
	switch t := f.(type) {
	case string:
		return t, nil
	default:
		b, _ := json.Marshal(t)
		return string(b), nil
	}
}

// awsSSMBackend resolves "aws-ssm:/parameter/name" (SecureString decrypted).
type awsSSMBackend struct{ s *awsSession }

func (b *awsSSMBackend) Resolve(ctx context.Context, name string) (string, error) {
	if name == "" {
		return "", errors.New("aws-ssm reference must look like aws-ssm:/parameter/name")
	}
	cfg, err := b.s.config(ctx)
	if err != nil {
		return "", err
	}
	c := ssm.NewFromConfig(cfg, func(o *ssm.Options) {
		if r := regionFromARN(name); r != "" {
			o.Region = r
		}
	})
	out, err := c.GetParameter(ctx, &ssm.GetParameterInput{Name: aws.String(name), WithDecryption: aws.Bool(true)})
	if err != nil {
		return "", fmt.Errorf("aws ssm parameter store: %w", err)
	}
	if out.Parameter == nil || out.Parameter.Value == nil {
		return "", errors.New("aws ssm returned an empty parameter")
	}
	return *out.Parameter.Value, nil
}

func init() {
	s := &awsSession{}
	Register("aws-sm", &awsSMBackend{s: s})
	Register("aws-ssm", &awsSSMBackend{s: s})
}
