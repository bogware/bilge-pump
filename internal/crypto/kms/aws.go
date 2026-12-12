package kms

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/kms"

	"github.com/bogware/bilge-pump/internal/config"
)

// awsWrapper wraps with AWS KMS Encrypt/Decrypt. Credentials come from the
// default AWS chain (environment, shared config, web identity, ECS task
// role, IMDS). The region is the configured one, else the region of a key
// ARN, else the default region. The endpoint can be overridden with
// AWS_ENDPOINT_URL_KMS.
type awsWrapper struct {
	keyID  string
	region string

	once   sync.Once
	client *kms.Client
	err    error
}

func newAWS(w config.KeyWrapper) (*awsWrapper, error) {
	if w.KeyID == "" {
		return nil, errors.New("keyId is required")
	}
	region := w.Region
	if region == "" {
		// A key or alias ARN names its region; honour it instead of the
		// ambient default region, which may point elsewhere.
		region = regionFromKeyARN(w.KeyID)
	}
	return &awsWrapper{keyID: w.KeyID, region: region}, nil
}

func (a *awsWrapper) Type() string { return "aws-kms" }
func (a *awsWrapper) ID() string   { return "aws-kms:" + a.keyID }

func (a *awsWrapper) kms(ctx context.Context) (*kms.Client, error) {
	a.once.Do(func() {
		var opts []func(*awsconfig.LoadOptions) error
		if a.region != "" {
			opts = append(opts, awsconfig.WithRegion(a.region))
		}
		cfg, err := awsconfig.LoadDefaultConfig(ctx, opts...)
		if err != nil {
			a.err = fmt.Errorf("loading AWS configuration: %w", err)
			return
		}
		a.client = kms.NewFromConfig(cfg)
	})
	return a.client, a.err
}

func (a *awsWrapper) encCtx() map[string]string { return map[string]string{"app": aad} }

func (a *awsWrapper) Wrap(ctx context.Context, plaintext []byte) ([]byte, error) {
	c, err := a.kms(ctx)
	if err != nil {
		return nil, err
	}
	out, err := c.Encrypt(ctx, &kms.EncryptInput{
		KeyId:             aws.String(a.keyID),
		Plaintext:         plaintext,
		EncryptionContext: a.encCtx(),
	})
	if err != nil {
		return nil, fmt.Errorf("aws kms encrypt: %w", err)
	}
	return out.CiphertextBlob, nil
}

func (a *awsWrapper) Unwrap(ctx context.Context, ciphertext []byte) ([]byte, error) {
	c, err := a.kms(ctx)
	if err != nil {
		return nil, err
	}
	out, err := c.Decrypt(ctx, &kms.DecryptInput{
		// KeyId pins decryption to the configured key, so a ciphertext
		// produced under a different key is rejected.
		KeyId:             aws.String(a.keyID),
		CiphertextBlob:    ciphertext,
		EncryptionContext: a.encCtx(),
	})
	if err != nil {
		return nil, fmt.Errorf("aws kms decrypt: %w", err)
	}
	return out.Plaintext, nil
}

// regionFromKeyARN returns the region of a KMS key or alias ARN
// (arn:PARTITION:kms:REGION:ACCOUNT:key/ID), or "" for key IDs and alias names.
func regionFromKeyARN(id string) string {
	if !strings.HasPrefix(id, "arn:") {
		return ""
	}
	parts := strings.SplitN(id, ":", 6)
	if len(parts) < 6 || parts[2] != "kms" {
		return ""
	}
	return parts[3]
}
