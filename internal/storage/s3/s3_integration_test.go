//go:build integration

package s3

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/storage"
	"github.com/bogware/bilge-pump/internal/storage/storagetest"
)

// Throwaway credentials of the local MinIO emulator (deploy/docker/compose.test.yaml).
const (
	itAccess = "bilge-test-access"
	itSecret = "bilge-test-only-secret"
)

func plainLookup(_ context.Context, ref string) (string, error) {
	return strings.TrimPrefix(ref, "plain:"), nil
}

func itBackend(t *testing.T, bucket string, lock bool) storage.Backend {
	t.Helper()
	ep := os.Getenv("BILGE_IT_S3_ENDPOINT")
	if ep == "" {
		t.Skip("BILGE_IT_S3_ENDPOINT not set")
	}
	cfg := config.Storage{Type: "s3", Prefix: "it", S3: &config.S3Storage{
		Bucket: bucket, Region: "us-east-1", Endpoint: ep, UsePathStyle: true, Insecure: true,
		AccessKeyID: "plain:" + itAccess, SecretAccessKey: "plain:" + itSecret,
	}}
	ensureBucket(t, cfg, lock)
	b, err := storage.Open(context.Background(), "s3-it", cfg, plainLookup)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// ensureBucket creates the bucket when the compose init container did not.
func ensureBucket(t *testing.T, cfg config.Storage, lock bool) {
	t.Helper()
	ctx := context.Background()
	client := awss3.New(awss3.Options{
		Region:       "us-east-1",
		BaseEndpoint: aws.String(cfg.S3.Endpoint),
		UsePathStyle: true,
		Credentials:  credentials.NewStaticCredentialsProvider(itAccess, itSecret, ""),
	})
	if _, err := client.HeadBucket(ctx, &awss3.HeadBucketInput{Bucket: aws.String(cfg.S3.Bucket)}); err == nil {
		return
	}
	_, err := client.CreateBucket(ctx, &awss3.CreateBucketInput{Bucket: aws.String(cfg.S3.Bucket), ObjectLockEnabledForBucket: aws.Bool(lock)})
	if err != nil && !strings.Contains(err.Error(), "BucketAlreadyOwnedByYou") {
		t.Fatalf("creating bucket %s: %v", cfg.S3.Bucket, err)
	}
}

func TestIntegrationConformance(t *testing.T) {
	storagetest.Run(t, func(t *testing.T) storage.Backend { return itBackend(t, "bilge-it", false) })
}

func TestIntegrationConformanceLockedBucket(t *testing.T) {
	// Versioned / Object Lock buckets take the version-aware delete path.
	storagetest.Run(t, func(t *testing.T) storage.Backend { return itBackend(t, "bilge-it-lock", true) })
}

func TestIntegrationImmutable(t *testing.T) {
	storagetest.RunImmutable(t, func(t *testing.T) storage.Backend { return itBackend(t, "bilge-it-lock", true) }, 3*time.Second)
}
