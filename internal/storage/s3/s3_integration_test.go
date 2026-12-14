//go:build integration

package s3

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/storage"
	"github.com/bogware/bilge-pump/internal/storage/storagetest"
)

// The suite runs against one of two targets:
//
//   - the local MinIO emulator (deploy/docker/compose.test.yaml), selected by
//     BILGE_PUMP_IT_S3_ENDPOINT. Buckets are created on demand.
//   - real AWS S3, selected by BILGE_PUMP_IT_S3_BUCKET (a versioned or plain
//     bucket) and/or BILGE_PUMP_IT_S3_LOCK_BUCKET (a bucket created with Object
//     Lock enabled). Buckets must already exist; credentials come from the
//     default AWS chain and BILGE_PUMP_IT_S3_REGION selects the region.
//
// Nothing account specific is hard-coded here.

// Throwaway credentials of the local MinIO emulator (deploy/docker/compose.test.yaml).
const (
	itAccess = "bilge-pump-test-access"
	itSecret = "bilge-pump-test-only-secret"
)

func plainLookup(_ context.Context, ref string) (string, error) {
	return strings.TrimPrefix(ref, "plain:"), nil
}

// itBackend opens the plain (lock=false) or Object Lock (lock=true) test
// bucket of the selected target.
func itBackend(t *testing.T, lock bool) storage.Backend {
	t.Helper()
	cfg := itConfig(t, lock)
	b, err := storage.Open(context.Background(), "s3-it", cfg, plainLookup)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func itConfig(t *testing.T, lock bool) config.Storage {
	t.Helper()
	if ep := os.Getenv("BILGE_PUMP_IT_S3_ENDPOINT"); ep != "" {
		bucket := "bilge-pump-it"
		if lock {
			bucket = "bilge-pump-it-lock"
		}
		cfg := config.Storage{Type: "s3", Prefix: "it", S3: &config.S3Storage{
			Bucket: bucket, Region: "us-east-1", Endpoint: ep, UsePathStyle: true, Insecure: true,
			AccessKeyID: "plain:" + itAccess, SecretAccessKey: "plain:" + itSecret,
		}}
		ensureBucket(t, cfg, lock)
		return cfg
	}
	env := "BILGE_PUMP_IT_S3_BUCKET"
	if lock {
		env = "BILGE_PUMP_IT_S3_LOCK_BUCKET"
	}
	bucket := os.Getenv(env)
	if bucket == "" {
		t.Skipf("neither BILGE_PUMP_IT_S3_ENDPOINT nor %s is set", env)
	}
	return config.Storage{Type: "s3", Prefix: "it", S3: &config.S3Storage{
		Bucket: bucket, Region: os.Getenv("BILGE_PUMP_IT_S3_REGION"),
	}}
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

// defaultRetention returns the bucket's default Object Lock rule, if any.
func defaultRetention(t *testing.T, b *Backend) *types.DefaultRetention {
	t.Helper()
	out, err := b.Client().GetObjectLockConfiguration(context.Background(), &awss3.GetObjectLockConfigurationInput{Bucket: aws.String(b.bucket)})
	if err != nil || out.ObjectLockConfiguration == nil || out.ObjectLockConfiguration.Rule == nil {
		return nil
	}
	return out.ObjectLockConfiguration.Rule.DefaultRetention
}

// lockedBackend opens the Object Lock bucket and skips when it has a default
// retention rule (every plain write would then be locked for days, which the
// generic suites cannot clean up).
func lockedBackend(t *testing.T) storage.Backend {
	t.Helper()
	b := itBackend(t, true)
	if dr := defaultRetention(t, b.(*Backend)); dr != nil {
		_ = b.Close()
		t.Skip("lock bucket has a default retention rule; see TestIntegrationDefaultRetention")
	}
	return b
}

func TestIntegrationConformance(t *testing.T) {
	storagetest.Run(t, func(t *testing.T) storage.Backend { return itBackend(t, false) })
}

func TestIntegrationConformanceLockedBucket(t *testing.T) {
	// Versioned / Object Lock buckets take the version-aware delete path.
	storagetest.Run(t, lockedBackend)
}

func TestIntegrationImmutable(t *testing.T) {
	storagetest.RunImmutable(t, lockedBackend, 3*time.Second)
}

// TestIntegrationVersionedDeleteLeavesNothing checks that Delete on a
// versioned bucket removes every version (not just adds a delete marker).
func TestIntegrationVersionedDeleteLeavesNothing(t *testing.T) {
	b := itBackend(t, false).(*Backend)
	defer b.Close()
	if !b.versioned {
		t.Skip("bucket is not versioned")
	}
	ctx := context.Background()
	key := "versioned-delete/" + time.Now().Format("20060102T150405.000000000")
	for _, s := range []string{"v1", "v2", "v3"} {
		if err := b.Put(ctx, key, strings.NewReader(s), int64(len(s)), storage.PutOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.Delete(ctx, key); err != nil {
		t.Fatal(err)
	}
	full, _ := b.full(key)
	vs, err := b.versions(ctx, full)
	if err != nil {
		t.Fatal(err)
	}
	if len(vs) != 0 {
		t.Fatalf("%d versions/delete markers left after Delete", len(vs))
	}
}

// TestIntegrationLockIsEnforced proves that retention set by bilge-pump is
// enforced by the service itself, not only by bilge-pump's pre-delete check: a
// raw versioned DeleteObject without governance bypass must fail.
func TestIntegrationLockIsEnforced(t *testing.T) {
	b := lockedBackend(t).(*Backend)
	defer b.Close()
	ctx := context.Background()
	key := "lock-enforced/" + time.Now().Format("20060102T150405.000000000")
	full, _ := b.full(key)
	until := time.Now().Add(5 * time.Second).Truncate(time.Second).Add(time.Second)
	if err := b.Put(ctx, key, strings.NewReader("x"), 1, storage.PutOptions{Retention: storage.RetentionGovernance, RetainUntil: until}); err != nil {
		t.Fatal(err)
	}
	vs, err := b.versions(ctx, full)
	if err != nil || len(vs) != 1 {
		t.Fatalf("versions = %v, %v", vs, err)
	}
	_, err = b.client.DeleteObject(ctx, &awss3.DeleteObjectInput{Bucket: aws.String(b.bucket), Key: aws.String(full), VersionId: aws.String(vs[0].id)})
	if err == nil {
		t.Fatal("service accepted deleting a locked version")
	}
	if !isLockDenied(err) {
		t.Fatalf("want an Object Lock denial from the service, got %v", err)
	}
	time.Sleep(time.Until(until) + 1500*time.Millisecond)
	if err := b.Delete(ctx, key); err != nil {
		t.Fatalf("Delete after expiry: %v", err)
	}
}

// TestIntegrationDefaultRetention runs against a lock bucket that has a
// default retention rule (GOVERNANCE recommended, so the test can clean up
// with a governance bypass): objects written without explicit retention are
// still locked, Stat reports it and Delete refuses with ErrImmutable.
func TestIntegrationDefaultRetention(t *testing.T) {
	b := itBackend(t, true).(*Backend)
	defer b.Close()
	dr := defaultRetention(t, b)
	if dr == nil {
		t.Skip("lock bucket has no default retention rule")
	}
	if dr.Mode != types.ObjectLockRetentionModeGovernance {
		t.Skip("default retention is not GOVERNANCE; refusing to write objects that cannot be cleaned up")
	}
	ctx := context.Background()
	key := "default-retention/" + time.Now().Format("20060102T150405.000000000")
	full, _ := b.full(key)
	t.Cleanup(func() {
		vs, _ := b.versions(ctx, full)
		for _, v := range vs {
			_, err := b.client.DeleteObject(ctx, &awss3.DeleteObjectInput{
				Bucket: aws.String(b.bucket), Key: aws.String(full), VersionId: aws.String(v.id),
				BypassGovernanceRetention: aws.Bool(true),
			})
			if err != nil {
				t.Logf("cleanup of %s@%s: %v", full, v.id, err)
			}
		}
	})
	if err := b.Put(ctx, key, bytes.NewReader([]byte("default")), 7, storage.PutOptions{}); err != nil {
		t.Fatal(err)
	}
	oi, err := b.Stat(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if oi.Retention != storage.RetentionGovernance || time.Until(oi.RetainUntil) < time.Hour {
		t.Fatalf("Stat = retention %q until %v; want default governance lock", oi.Retention, oi.RetainUntil)
	}
	if err := b.Delete(ctx, key); !errors.Is(err, storage.ErrImmutable) {
		t.Fatalf("Delete: want ErrImmutable, got %v", err)
	}
	// Shortening a governance lock needs s3:BypassGovernanceRetention, which
	// bilge-pump never uses: SetRetention must report ErrImmutable, not succeed.
	if err := b.SetRetention(ctx, key, storage.RetentionGovernance, time.Now().Add(time.Minute)); !errors.Is(err, storage.ErrImmutable) {
		t.Fatalf("SetRetention shorten: want ErrImmutable, got %v", err)
	}
	// Extending is allowed.
	if err := b.SetRetention(ctx, key, storage.RetentionGovernance, oi.RetainUntil.Add(time.Hour)); err != nil {
		t.Fatalf("SetRetention extend: %v", err)
	}
	if got, _ := b.Get(ctx, key); got == nil {
		t.Fatal("object unreadable")
	} else {
		got.Close()
	}
}
