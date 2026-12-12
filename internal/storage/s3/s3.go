// Package s3 implements storage.Backend on Amazon S3 and S3-compatible
// object stores (MinIO, Wasabi, Cloudflare R2, Backblaze B2, Ceph RGW, ...).
//
// Credentials come from the configured static keys, or from the default AWS
// chain (environment, shared config/profile, web identity, ECS task role,
// EC2 instance metadata), optionally followed by an AssumeRole.
//
// Uploads use the S3 transfer manager: small objects are sent with a single
// PutObject, larger or unknown-size streams with multipart uploads. Every
// upload carries a CRC32 checksum.
//
// Immutability uses S3 Object Lock (the bucket must have Object Lock enabled
// at creation). Because Object Lock buckets are versioned, Delete removes
// every version of a key and refuses with storage.ErrImmutable when any
// version is still under retention or legal hold — a plain DeleteObject
// would only add a delete marker.
package s3

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/feature/s3/transfermanager"
	tmtypes "github.com/aws/aws-sdk-go-v2/feature/s3/transfermanager/types"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/storage"
	"github.com/bogware/bilge-pump/internal/storage/internal/objkey"
)

const kind = "s3"

// Part size used for streams of unknown size. With S3's 10,000 part limit
// this caps unknown-size uploads at ~320 GiB; known sizes adapt automatically.
const streamPartSize = 32 << 20

func init() {
	storage.Register(kind, func(ctx context.Context, name string, cfg config.Storage, secrets storage.SecretLookup) (storage.Backend, error) {
		if cfg.S3 == nil {
			return nil, errors.New("s3 storage: s3 section is required")
		}
		return New(ctx, name, cfg.Prefix, *cfg.S3, secrets)
	})
}

// Backend is an S3 bucket (below an optional prefix).
type Backend struct {
	name   string
	bucket string
	root   string
	cfg    config.S3Storage
	client *awss3.Client
	tm     *transfermanager.Client

	lockEnabled bool
	versioned   bool
}

var (
	_ storage.Backend   = (*Backend)(nil)
	_ storage.Immutable = (*Backend)(nil)
)

// Endpoint normalizes and validates a custom endpoint URL.
func Endpoint(raw string, insecure bool) (string, error) {
	if raw == "" {
		return "", nil
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	if strings.HasPrefix(strings.ToLower(raw), "http://") && !insecure {
		return "", errors.New("s3 storage: plain http endpoint requires insecure: true (local emulators only)")
	}
	return strings.TrimRight(raw, "/"), nil
}

// New connects to the bucket and probes its Object Lock / versioning state.
func New(ctx context.Context, name, prefix string, cfg config.S3Storage, secrets storage.SecretLookup) (*Backend, error) {
	if cfg.Bucket == "" {
		return nil, errors.New("s3 storage: bucket is required")
	}
	root, err := objkey.NormalizePrefix(prefix)
	if err != nil {
		return nil, err
	}
	endpoint, err := Endpoint(cfg.Endpoint, cfg.Insecure)
	if err != nil {
		return nil, err
	}
	lookup := func(ref config.SecretRef) (string, error) {
		if ref == "" || secrets == nil {
			return "", nil
		}
		return secrets(ctx, string(ref))
	}

	opts := []func(*awsconfig.LoadOptions) error{
		awsconfig.WithRetryMaxAttempts(8),
		awsconfig.WithAppID("bilge-pump"),
	}
	if cfg.Region != "" {
		opts = append(opts, awsconfig.WithRegion(cfg.Region))
	}
	if cfg.Profile != "" {
		opts = append(opts, awsconfig.WithSharedConfigProfile(cfg.Profile))
	}
	if cfg.AccessKeyID != "" {
		ak, err := lookup(cfg.AccessKeyID)
		if err != nil {
			return nil, fmt.Errorf("s3 storage: access key: %w", err)
		}
		sk, err := lookup(cfg.SecretAccessKey)
		if err != nil {
			return nil, fmt.Errorf("s3 storage: secret key: %w", err)
		}
		st, err := lookup(cfg.SessionToken)
		if err != nil {
			return nil, fmt.Errorf("s3 storage: session token: %w", err)
		}
		opts = append(opts, awsconfig.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(ak, sk, st)))
	}
	awsCfg, err := awsconfig.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("s3 storage: loading AWS configuration: %w", err)
	}
	if awsCfg.Region == "" {
		awsCfg.Region = "us-east-1"
	}
	if cfg.RoleARN != "" {
		stsClient := sts.NewFromConfig(awsCfg)
		awsCfg.Credentials = aws.NewCredentialsCache(stscreds.NewAssumeRoleProvider(stsClient, cfg.RoleARN, func(o *stscreds.AssumeRoleOptions) {
			o.RoleSessionName = "bilge-pump"
			if cfg.ExternalID != "" {
				o.ExternalID = aws.String(cfg.ExternalID)
			}
		}))
	}
	client := awss3.NewFromConfig(awsCfg, func(o *awss3.Options) {
		if endpoint != "" {
			o.BaseEndpoint = aws.String(endpoint)
		}
		o.UsePathStyle = cfg.UsePathStyle
	})
	b := &Backend{
		name:   name,
		bucket: cfg.Bucket,
		root:   root,
		cfg:    cfg,
		client: client,
		tm:     transfermanager.New(client, func(o *transfermanager.Options) { o.Concurrency = 4 }),
	}
	if err := b.probe(ctx); err != nil {
		return nil, err
	}
	return b, nil
}

func (b *Backend) probe(ctx context.Context) error {
	if _, err := b.client.HeadBucket(ctx, &awss3.HeadBucketInput{Bucket: aws.String(b.bucket)}); err != nil {
		if errors.Is(mapErr(err), storage.ErrNotFound) {
			return objkey.Wrap(kind, "open bucket", b.bucket, fmt.Errorf("bucket does not exist: %w", err))
		}
		// Limited permissions (no s3:ListBucket) are tolerated here; real
		// operations will report precise errors.
	}
	if out, err := b.client.GetObjectLockConfiguration(ctx, &awss3.GetObjectLockConfigurationInput{Bucket: aws.String(b.bucket)}); err == nil &&
		out.ObjectLockConfiguration != nil && out.ObjectLockConfiguration.ObjectLockEnabled == types.ObjectLockEnabledEnabled {
		b.lockEnabled = true
		b.versioned = true
	}
	if !b.versioned {
		if out, err := b.client.GetBucketVersioning(ctx, &awss3.GetBucketVersioningInput{Bucket: aws.String(b.bucket)}); err == nil &&
			(out.Status == types.BucketVersioningStatusEnabled || out.Status == types.BucketVersioningStatusSuspended) {
			b.versioned = true
		}
	}
	return nil
}

// Name implements storage.Backend.
func (b *Backend) Name() string { return b.name }

// Kind implements storage.Backend.
func (b *Backend) Kind() string { return kind }

// Capabilities implements storage.Backend. AtomicCreate relies on
// conditional writes (If-None-Match: *), supported by AWS S3 and current
// MinIO; verify support on other S3-compatible services.
func (b *Backend) Capabilities() storage.Capabilities {
	return storage.Capabilities{
		ObjectLock:    b.lockEnabled,
		LegalHold:     b.lockEnabled,
		Versioning:    b.versioned,
		AtomicCreate:  true,
		RangeRead:     true,
		StorageClass:  true,
		ServerSideEnc: true,
	}
}

func (b *Backend) full(key string) (string, error) {
	if err := objkey.Validate(key); err != nil {
		return "", err
	}
	return b.root + key, nil
}

// mapErr translates S3 errors into storage sentinels.
func mapErr(err error) error {
	if err == nil {
		return nil
	}
	var nsk *types.NoSuchKey
	var nf *types.NotFound
	var nsb *types.NoSuchBucket
	if errors.As(err, &nsk) || errors.As(err, &nf) || errors.As(err, &nsb) {
		return objkey.Mark(storage.ErrNotFound, err)
	}
	var ae smithy.APIError
	if errors.As(err, &ae) {
		switch ae.ErrorCode() {
		case "NoSuchKey", "NotFound", "NoSuchVersion", "NoSuchBucket":
			return objkey.Mark(storage.ErrNotFound, err)
		case "PreconditionFailed", "ConditionalRequestConflict":
			return objkey.Mark(storage.ErrAlreadyExists, err)
		case "InvalidRange":
			return err
		}
	}
	var re *awshttp.ResponseError
	if errors.As(err, &re) {
		switch re.HTTPStatusCode() {
		case http.StatusNotFound:
			return objkey.Mark(storage.ErrNotFound, err)
		case http.StatusPreconditionFailed:
			return objkey.Mark(storage.ErrAlreadyExists, err)
		}
	}
	return err
}

func isAccessDenied(err error) bool {
	var ae smithy.APIError
	if errors.As(err, &ae) {
		return ae.ErrorCode() == "AccessDenied"
	}
	return false
}

// isLockDenied reports whether the service refused an operation because of
// Object Lock retention or a legal hold. AWS answers AccessDenied; MinIO and
// some other S3-compatible stores answer 400 InvalidRequest ("Object is WORM
// protected and cannot be overwritten") or ObjectLocked instead.
func isLockDenied(err error) bool {
	if isAccessDenied(err) {
		return true
	}
	var ae smithy.APIError
	if !errors.As(err, &ae) {
		return false
	}
	switch ae.ErrorCode() {
	case "ObjectLocked":
		return true
	case "InvalidRequest":
		msg := strings.ToLower(ae.ErrorMessage())
		return strings.Contains(msg, "worm protected") || strings.Contains(msg, "object is locked")
	}
	return false
}

func toLockMode(m storage.RetentionMode) (tmtypes.ObjectLockMode, types.ObjectLockRetentionMode) {
	switch m {
	case storage.RetentionCompliance:
		return tmtypes.ObjectLockModeCompliance, types.ObjectLockRetentionModeCompliance
	default:
		return tmtypes.ObjectLockModeGovernance, types.ObjectLockRetentionModeGovernance
	}
}

func fromLockMode(m string) storage.RetentionMode {
	switch strings.ToUpper(m) {
	case "COMPLIANCE":
		return storage.RetentionCompliance
	case "GOVERNANCE":
		return storage.RetentionGovernance
	}
	return storage.RetentionNone
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// Put implements storage.Backend.
func (b *Backend) Put(ctx context.Context, key string, r io.Reader, size int64, opts storage.PutOptions) error {
	full, err := b.full(key)
	if err != nil {
		return objkey.Wrap(kind, "put", key, err)
	}
	if err := ctx.Err(); err != nil {
		return objkey.Wrap(kind, "put", key, err)
	}
	in := &transfermanager.UploadObjectInput{
		Bucket:            aws.String(b.bucket),
		Key:               aws.String(full),
		Body:              ctxReader{ctx: ctx, r: r},
		ChecksumAlgorithm: tmtypes.ChecksumAlgorithmCrc32,
		Metadata:          opts.Metadata,
	}
	if opts.ContentType != "" {
		in.ContentType = aws.String(opts.ContentType)
	}
	sc := opts.StorageClass
	if sc == "" {
		sc = b.cfg.StorageClass
	}
	if sc != "" {
		in.StorageClass = tmtypes.StorageClass(sc)
	}
	switch strings.ToLower(b.cfg.SSE) {
	case "":
	case "aes256":
		in.ServerSideEncryption = tmtypes.ServerSideEncryptionAes256
	case "aws:kms":
		in.ServerSideEncryption = tmtypes.ServerSideEncryptionAwsKms
	case "aws:kms:dsse":
		in.ServerSideEncryption = tmtypes.ServerSideEncryptionAwsKmsDsse
	default:
		return objkey.Wrap(kind, "put", key, fmt.Errorf("unsupported sse %q", b.cfg.SSE))
	}
	if b.cfg.KMSKeyID != "" && in.ServerSideEncryption != "" && in.ServerSideEncryption != tmtypes.ServerSideEncryptionAes256 {
		in.SSEKMSKeyID = aws.String(b.cfg.KMSKeyID)
	}
	if opts.IfNotExists {
		in.IfNoneMatch = aws.String("*")
	}
	if !opts.RetainUntil.IsZero() || opts.LegalHold {
		if !b.lockEnabled {
			return objkey.Wrap(kind, "put", key, fmt.Errorf("bucket %s does not have Object Lock enabled: %w", b.bucket, storage.ErrNotSupported))
		}
		if !opts.RetainUntil.IsZero() {
			m, _ := toLockMode(opts.Retention)
			in.ObjectLockMode = m
			until := opts.RetainUntil.UTC()
			in.ObjectLockRetainUntilDate = &until
		}
		if opts.LegalHold {
			in.ObjectLockLegalHoldStatus = tmtypes.ObjectLockLegalHoldStatusOn
		}
	}
	_, err = b.tm.UploadObject(ctx, in, func(o *transfermanager.Options) {
		if size < 0 {
			o.PartSizeBytes = streamPartSize
		}
	})
	if err != nil {
		return objkey.Wrap(kind, "put", key, mapErr(err))
	}
	return nil
}

// Get implements storage.Backend.
func (b *Backend) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	return b.GetRange(ctx, key, 0, -1)
}

// GetRange implements storage.Backend.
func (b *Backend) GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	full, err := b.full(key)
	if err != nil {
		return nil, objkey.Wrap(kind, "get", key, err)
	}
	in := &awss3.GetObjectInput{Bucket: aws.String(b.bucket), Key: aws.String(full)}
	switch {
	case length == 0:
		if _, err := b.Stat(ctx, key); err != nil {
			return nil, err
		}
		return io.NopCloser(strings.NewReader("")), nil
	case length > 0:
		in.Range = aws.String(fmt.Sprintf("bytes=%d-%d", offset, offset+length-1))
	case offset > 0:
		in.Range = aws.String(fmt.Sprintf("bytes=%d-", offset))
	}
	out, err := b.client.GetObject(ctx, in)
	if err != nil {
		return nil, objkey.Wrap(kind, "get", key, mapErr(err))
	}
	return out.Body, nil
}

// Stat implements storage.Backend.
func (b *Backend) Stat(ctx context.Context, key string) (storage.ObjectInfo, error) {
	full, err := b.full(key)
	if err != nil {
		return storage.ObjectInfo{}, objkey.Wrap(kind, "stat", key, err)
	}
	out, err := b.client.HeadObject(ctx, &awss3.HeadObjectInput{Bucket: aws.String(b.bucket), Key: aws.String(full)})
	if err != nil {
		return storage.ObjectInfo{}, objkey.Wrap(kind, "stat", key, mapErr(err))
	}
	info := storage.ObjectInfo{
		Key:          key,
		Size:         aws.ToInt64(out.ContentLength),
		ModTime:      aws.ToTime(out.LastModified),
		ETag:         strings.Trim(aws.ToString(out.ETag), `"`),
		ContentType:  aws.ToString(out.ContentType),
		Metadata:     out.Metadata,
		RetainUntil:  aws.ToTime(out.ObjectLockRetainUntilDate),
		Retention:    fromLockMode(string(out.ObjectLockMode)),
		LegalHold:    out.ObjectLockLegalHoldStatus == types.ObjectLockLegalHoldStatusOn,
		StorageClass: string(out.StorageClass),
	}
	if info.ContentType == "binary/octet-stream" {
		info.ContentType = "" // S3's default when none was set
	}
	return info, nil
}

// List implements storage.Backend.
func (b *Backend) List(ctx context.Context, prefix string, fn func(storage.ObjectInfo) error) error {
	if err := objkey.ValidatePrefix(prefix); err != nil {
		return objkey.Wrap(kind, "list", prefix, err)
	}
	p := awss3.NewListObjectsV2Paginator(b.client, &awss3.ListObjectsV2Input{
		Bucket: aws.String(b.bucket),
		Prefix: aws.String(b.root + prefix),
	})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return objkey.Wrap(kind, "list", prefix, mapErr(err))
		}
		for _, o := range page.Contents {
			k := strings.TrimPrefix(aws.ToString(o.Key), b.root)
			if err := fn(storage.ObjectInfo{
				Key:          k,
				Size:         aws.ToInt64(o.Size),
				ModTime:      aws.ToTime(o.LastModified),
				ETag:         strings.Trim(aws.ToString(o.ETag), `"`),
				StorageClass: string(o.StorageClass),
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

type objVersion struct {
	id     string
	marker bool
}

func (b *Backend) versions(ctx context.Context, full string) ([]objVersion, error) {
	var out []objVersion
	p := awss3.NewListObjectVersionsPaginator(b.client, &awss3.ListObjectVersionsInput{
		Bucket: aws.String(b.bucket),
		Prefix: aws.String(full),
	})
	for p.HasMorePages() {
		page, err := p.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, v := range page.Versions {
			if aws.ToString(v.Key) == full {
				out = append(out, objVersion{id: aws.ToString(v.VersionId)})
			}
		}
		for _, m := range page.DeleteMarkers {
			if aws.ToString(m.Key) == full {
				out = append(out, objVersion{id: aws.ToString(m.VersionId), marker: true})
			}
		}
	}
	return out, nil
}

// Delete implements storage.Backend.
func (b *Backend) Delete(ctx context.Context, key string) error {
	full, err := b.full(key)
	if err != nil {
		return objkey.Wrap(kind, "delete", key, err)
	}
	if !b.versioned {
		_, err := b.client.DeleteObject(ctx, &awss3.DeleteObjectInput{Bucket: aws.String(b.bucket), Key: aws.String(full)})
		if err != nil && !errors.Is(mapErr(err), storage.ErrNotFound) {
			return objkey.Wrap(kind, "delete", key, mapErr(err))
		}
		return nil
	}
	vs, err := b.versions(ctx, full)
	if err != nil {
		return objkey.Wrap(kind, "delete", key, mapErr(err))
	}
	if b.lockEnabled {
		now := time.Now()
		for _, v := range vs {
			if v.marker {
				continue
			}
			h, err := b.client.HeadObject(ctx, &awss3.HeadObjectInput{Bucket: aws.String(b.bucket), Key: aws.String(full), VersionId: aws.String(v.id)})
			if err != nil {
				if errors.Is(mapErr(err), storage.ErrNotFound) {
					continue
				}
				return objkey.Wrap(kind, "delete", key, mapErr(err))
			}
			if h.ObjectLockLegalHoldStatus == types.ObjectLockLegalHoldStatusOn ||
				(h.ObjectLockRetainUntilDate != nil && h.ObjectLockRetainUntilDate.After(now)) {
				return objkey.Wrap(kind, "delete", key, storage.ErrImmutable)
			}
		}
	}
	for _, v := range vs {
		_, err := b.client.DeleteObject(ctx, &awss3.DeleteObjectInput{Bucket: aws.String(b.bucket), Key: aws.String(full), VersionId: aws.String(v.id)})
		if err != nil {
			if isLockDenied(err) && b.lockEnabled {
				return objkey.Wrap(kind, "delete", key, objkey.Mark(storage.ErrImmutable, err))
			}
			if !errors.Is(mapErr(err), storage.ErrNotFound) {
				return objkey.Wrap(kind, "delete", key, mapErr(err))
			}
		}
	}
	return nil
}

// SetRetention implements storage.Immutable.
func (b *Backend) SetRetention(ctx context.Context, key string, mode storage.RetentionMode, until time.Time) error {
	full, err := b.full(key)
	if err != nil {
		return objkey.Wrap(kind, "set retention", key, err)
	}
	if !b.lockEnabled {
		return objkey.Wrap(kind, "set retention", key, storage.ErrNotSupported)
	}
	_, m := toLockMode(mode)
	u := until.UTC()
	_, err = b.client.PutObjectRetention(ctx, &awss3.PutObjectRetentionInput{
		Bucket:    aws.String(b.bucket),
		Key:       aws.String(full),
		Retention: &types.ObjectLockRetention{Mode: m, RetainUntilDate: &u},
	})
	if err != nil {
		if isLockDenied(err) {
			return objkey.Wrap(kind, "set retention", key, objkey.Mark(storage.ErrImmutable, err))
		}
		return objkey.Wrap(kind, "set retention", key, mapErr(err))
	}
	return nil
}

// SetLegalHold implements storage.Immutable.
func (b *Backend) SetLegalHold(ctx context.Context, key string, on bool) error {
	full, err := b.full(key)
	if err != nil {
		return objkey.Wrap(kind, "set legal hold", key, err)
	}
	if !b.lockEnabled {
		return objkey.Wrap(kind, "set legal hold", key, storage.ErrNotSupported)
	}
	status := types.ObjectLockLegalHoldStatusOff
	if on {
		status = types.ObjectLockLegalHoldStatusOn
	}
	_, err = b.client.PutObjectLegalHold(ctx, &awss3.PutObjectLegalHoldInput{
		Bucket:    aws.String(b.bucket),
		Key:       aws.String(full),
		LegalHold: &types.ObjectLockLegalHold{Status: status},
	})
	return objkey.Wrap(kind, "set legal hold", key, mapErr(err))
}

// Client exposes the underlying S3 client (tests, diagnostics).
func (b *Backend) Client() *awss3.Client { return b.client }

// Close implements storage.Backend.
func (b *Backend) Close() error { return nil }
