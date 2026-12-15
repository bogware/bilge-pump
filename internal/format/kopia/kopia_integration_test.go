//go:build integration

package kopia

import (
	"context"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"

	"github.com/bogware/bilge-pump/internal/config"
	bformat "github.com/bogware/bilge-pump/internal/format"
	"github.com/bogware/bilge-pump/internal/model"
)

// Object locks of data that snapshots still use are renewed, so a snapshot
// made of old data stays protected. Runs against the MinIO emulator of
// deploy/docker/compose.test.yaml.
func TestMaintenanceRenewsObjectLocks(t *testing.T) {
	ep := os.Getenv("BILGE_PUMP_IT_S3_ENDPOINT")
	if ep == "" {
		t.Skip("BILGE_PUMP_IT_S3_ENDPOINT is not set")
	}
	const (
		bucket = "bilge-pump-it-lock"
		access = "bilge-pump-test-access"      // throwaway credentials of the emulator
		secret = "bilge-pump-test-only-secret" //nolint:gosec // see above
	)
	ctx := context.Background()
	prefix := "kopia-" + model.NewID(time.Now())
	d := config.Destination{
		Name: "it", Format: Kind, Compression: config.Compression{Algorithm: "zstd"}, Encryption: config.Encryption{Mode: "none"},
		Storage: config.Storage{Type: "s3", Prefix: prefix, S3: &config.S3Storage{
			Bucket: bucket, Region: "us-east-1", Endpoint: ep, UsePathStyle: true, Insecure: true,
			AccessKeyID: "plain:" + access, SecretAccessKey: "plain:" + secret,
		}},
		Immutability: config.Immutability{Mode: "governance", Period: config.Duration(72 * time.Hour)},
	}
	f, err := bformat.Open(ctx, bformat.Options{
		Destination: d, CacheDir: tempDir(t), TempDir: tempDir(t), Logger: slog.New(slog.DiscardHandler), Hostname: "test-host", ToolVersion: "test",
		Secrets: func(_ context.Context, r config.SecretRef) (string, error) {
			return strings.TrimPrefix(string(r), "plain:"), nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Init(ctx); err != nil {
		t.Fatal(err)
	}
	write(t, f, makeWorkspace(t, unit("widgets")), time.Now(), nil)

	client := awss3.New(awss3.Options{Region: "us-east-1", BaseEndpoint: aws.String(ep), UsePathStyle: true,
		Credentials: credentials.NewStaticCredentialsProvider(access, secret, "")})
	locks := func() map[string]time.Time {
		t.Helper()
		out := map[string]time.Time{}
		list, err := client.ListObjectsV2(ctx, &awss3.ListObjectsV2Input{Bucket: aws.String(bucket), Prefix: aws.String(prefix + "/kopia/p")})
		if err != nil {
			t.Fatal(err)
		}
		for _, o := range list.Contents {
			h, err := client.HeadObject(ctx, &awss3.HeadObjectInput{Bucket: aws.String(bucket), Key: o.Key})
			if err != nil {
				t.Fatal(err)
			}
			out[*o.Key] = aws.ToTime(h.ObjectLockRetainUntilDate)
		}
		return out
	}
	before := locks()
	if len(before) == 0 {
		t.Fatal("no pack blobs found")
	}
	time.Sleep(3 * time.Second)
	if err := f.Maintenance(ctx, false); err != nil {
		t.Fatal(err)
	}
	after := locks()
	for k, was := range before {
		if was.IsZero() {
			t.Errorf("%s was written without a lock", k)
		}
		if !after[k].After(was) {
			t.Errorf("%s: lock not renewed (%s, then %s)", k, was, after[k])
		}
	}
}
