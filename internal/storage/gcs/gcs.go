// Package gcs implements storage.Backend on Google Cloud Storage.
//
// Credentials are a JSON key (service account, external account / workload
// identity federation, authorized user or impersonated service account)
// resolved from a secret reference, or Application Default Credentials.
//
// Immutability uses per-object retention (the bucket must have object
// retention enabled): governance maps to "Unlocked" and compliance to
// "Locked". Legal holds map to temporary holds, which work on any bucket.
package gcs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	gstorage "cloud.google.com/go/storage"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/storage"
	"github.com/bogware/bilge-pump/internal/storage/internal/objkey"
	"github.com/bogware/bilge-pump/internal/version"
)

const kind = "gcs"

const chunkSize = 16 << 20

func init() {
	storage.Register(kind, func(ctx context.Context, name string, cfg config.Storage, secrets storage.SecretLookup) (storage.Backend, error) {
		if cfg.GCS == nil {
			return nil, errors.New("gcs storage: gcs section is required")
		}
		return New(ctx, name, cfg.Prefix, *cfg.GCS, secrets)
	})
}

// Backend is a GCS bucket (below an optional prefix).
type Backend struct {
	name      string
	root      string
	cfg       config.GCSStorage
	client    *gstorage.Client
	bkt       *gstorage.BucketHandle
	retention bool
	now       func() time.Time
}

var (
	_ storage.Backend   = (*Backend)(nil)
	_ storage.Immutable = (*Backend)(nil)
)

// CredentialsType maps the "type" field of a credentials JSON document to
// the client option type.
func CredentialsType(data []byte) (option.CredentialsType, error) {
	var doc struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		return "", fmt.Errorf("credentials are not valid JSON: %w", err)
	}
	switch doc.Type {
	case "service_account":
		return option.ServiceAccount, nil
	case "external_account":
		return option.ExternalAccount, nil
	case "authorized_user":
		return option.AuthorizedUser, nil
	case "impersonated_service_account":
		return option.ImpersonatedServiceAccount, nil
	}
	return "", fmt.Errorf("unsupported credentials type %q", doc.Type)
}

// New connects to a bucket.
func New(ctx context.Context, name, prefix string, cfg config.GCSStorage, secrets storage.SecretLookup) (*Backend, error) {
	if cfg.Bucket == "" {
		return nil, errors.New("gcs storage: bucket is required")
	}
	root, err := objkey.NormalizePrefix(prefix)
	if err != nil {
		return nil, err
	}
	opts := []option.ClientOption{option.WithUserAgent(version.UserAgent())}
	var creds string
	if cfg.Credentials != "" && secrets != nil {
		if creds, err = secrets(ctx, string(cfg.Credentials)); err != nil {
			return nil, fmt.Errorf("gcs storage: credentials: %w", err)
		}
	}
	if creds != "" {
		ct, err := CredentialsType([]byte(creds))
		if err != nil {
			return nil, fmt.Errorf("gcs storage: %w", err)
		}
		opts = append(opts, option.WithAuthCredentialsJSON(ct, []byte(creds)))
	}
	if cfg.Endpoint != "" {
		opts = append(opts, option.WithEndpoint(cfg.Endpoint), gstorage.WithJSONReads())
		if creds == "" {
			opts = append(opts, option.WithoutAuthentication())
		}
	}
	client, err := gstorage.NewClient(ctx, opts...)
	if err != nil {
		return nil, objkey.Wrap(kind, "open", cfg.Bucket, err)
	}
	client.SetRetry(gstorage.WithPolicy(gstorage.RetryAlways), gstorage.WithMaxAttempts(8))
	b := &Backend{name: name, root: root, cfg: cfg, client: client, bkt: client.Bucket(cfg.Bucket), now: time.Now}
	attrs, err := b.bkt.Attrs(ctx)
	switch {
	case errors.Is(err, gstorage.ErrBucketNotExist):
		client.Close()
		return nil, objkey.Wrap(kind, "open bucket", cfg.Bucket, objkey.Mark(storage.ErrNotFound, err))
	case err == nil:
		b.retention = strings.EqualFold(attrs.ObjectRetentionMode, "Enabled")
	default:
		// Missing storage.buckets.get permission is tolerated.
	}
	return b, nil
}

// Name implements storage.Backend.
func (b *Backend) Name() string { return b.name }

// Kind implements storage.Backend.
func (b *Backend) Kind() string { return kind }

// Capabilities implements storage.Backend.
func (b *Backend) Capabilities() storage.Capabilities {
	return storage.Capabilities{
		ObjectLock:    b.retention,
		LegalHold:     true,
		AtomicCreate:  true,
		RangeRead:     true,
		StorageClass:  true,
		ServerSideEnc: true,
	}
}

// Client exposes the GCS client (tests, diagnostics).
func (b *Backend) Client() *gstorage.Client { return b.client }

func (b *Backend) object(key string) (*gstorage.ObjectHandle, error) {
	if err := objkey.Validate(key); err != nil {
		return nil, err
	}
	return b.bkt.Object(b.root + key), nil
}

func mapErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, gstorage.ErrObjectNotExist) || errors.Is(err, gstorage.ErrBucketNotExist) {
		return objkey.Mark(storage.ErrNotFound, err)
	}
	var ge *googleapi.Error
	if errors.As(err, &ge) {
		switch ge.Code {
		case http.StatusNotFound:
			return objkey.Mark(storage.ErrNotFound, err)
		case http.StatusPreconditionFailed:
			return objkey.Mark(storage.ErrAlreadyExists, err)
		case http.StatusForbidden:
			msg := strings.ToLower(ge.Message)
			if strings.Contains(msg, "retention") || strings.Contains(msg, "hold") {
				return objkey.Mark(storage.ErrImmutable, err)
			}
		}
	}
	return err
}

func gcsMode(m storage.RetentionMode) string {
	if m == storage.RetentionCompliance {
		return "Locked"
	}
	return "Unlocked"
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
func (b *Backend) Put(ctx context.Context, key string, r io.Reader, _ int64, opts storage.PutOptions) error {
	obj, err := b.object(key)
	if err != nil {
		return objkey.Wrap(kind, "put", key, err)
	}
	if err := ctx.Err(); err != nil {
		return objkey.Wrap(kind, "put", key, err)
	}
	if !opts.RetainUntil.IsZero() && !b.retention {
		return objkey.Wrap(kind, "put", key, fmt.Errorf("bucket does not have object retention enabled: %w", storage.ErrNotSupported))
	}
	if opts.IfNotExists {
		obj = obj.If(gstorage.Conditions{DoesNotExist: true})
	}
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	w := obj.NewWriter(wctx)
	w.ChunkSize = chunkSize
	w.ContentType = opts.ContentType
	w.ForceEmptyContentType = opts.ContentType == ""
	w.Metadata = opts.Metadata
	w.StorageClass = opts.StorageClass
	if w.StorageClass == "" {
		w.StorageClass = b.cfg.StorageClass
	}
	if !opts.RetainUntil.IsZero() {
		w.Retention = &gstorage.ObjectRetention{Mode: gcsMode(opts.Retention), RetainUntil: opts.RetainUntil.UTC()}
	}
	w.TemporaryHold = opts.LegalHold
	if _, err := io.Copy(w, ctxReader{ctx, r}); err != nil {
		cancel() // aborts the upload
		_ = w.Close()
		return objkey.Wrap(kind, "put", key, err)
	}
	if err := w.Close(); err != nil {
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
	obj, err := b.object(key)
	if err != nil {
		return nil, objkey.Wrap(kind, "get", key, err)
	}
	if length == 0 {
		if _, err := b.Stat(ctx, key); err != nil {
			return nil, err
		}
		return io.NopCloser(strings.NewReader("")), nil
	}
	rd, err := obj.NewRangeReader(ctx, offset, length)
	if err != nil {
		return nil, objkey.Wrap(kind, "get", key, mapErr(err))
	}
	return rd, nil
}

// Stat implements storage.Backend.
func (b *Backend) Stat(ctx context.Context, key string) (storage.ObjectInfo, error) {
	obj, err := b.object(key)
	if err != nil {
		return storage.ObjectInfo{}, objkey.Wrap(kind, "stat", key, err)
	}
	a, err := obj.Attrs(ctx)
	if err != nil {
		return storage.ObjectInfo{}, objkey.Wrap(kind, "stat", key, mapErr(err))
	}
	return b.info(key, a), nil
}

func (b *Backend) info(key string, a *gstorage.ObjectAttrs) storage.ObjectInfo {
	oi := storage.ObjectInfo{
		Key:          key,
		Size:         a.Size,
		ModTime:      a.Updated,
		ETag:         a.Etag,
		ContentType:  a.ContentType,
		Metadata:     a.Metadata,
		LegalHold:    a.TemporaryHold || a.EventBasedHold,
		StorageClass: a.StorageClass,
	}
	if a.Retention != nil {
		oi.RetainUntil = a.Retention.RetainUntil
		switch a.Retention.Mode {
		case "Locked":
			oi.Retention = storage.RetentionCompliance
		case "Unlocked":
			oi.Retention = storage.RetentionGovernance
		}
	}
	return oi
}

// List implements storage.Backend.
func (b *Backend) List(ctx context.Context, prefix string, fn func(storage.ObjectInfo) error) error {
	if err := objkey.ValidatePrefix(prefix); err != nil {
		return objkey.Wrap(kind, "list", prefix, err)
	}
	q := &gstorage.Query{Prefix: b.root + prefix}
	if err := q.SetAttrSelection([]string{"Name", "Size", "Updated", "Etag", "StorageClass"}); err != nil {
		return objkey.Wrap(kind, "list", prefix, err)
	}
	it := b.bkt.Objects(ctx, q)
	for {
		a, err := it.Next()
		if errors.Is(err, iterator.Done) {
			return nil
		}
		if err != nil {
			return objkey.Wrap(kind, "list", prefix, mapErr(err))
		}
		if err := fn(storage.ObjectInfo{
			Key:          strings.TrimPrefix(a.Name, b.root),
			Size:         a.Size,
			ModTime:      a.Updated,
			ETag:         a.Etag,
			StorageClass: a.StorageClass,
		}); err != nil {
			return err
		}
	}
}

// Delete implements storage.Backend.
func (b *Backend) Delete(ctx context.Context, key string) error {
	obj, err := b.object(key)
	if err != nil {
		return objkey.Wrap(kind, "delete", key, err)
	}
	a, err := obj.Attrs(ctx)
	if err != nil {
		if errors.Is(mapErr(err), storage.ErrNotFound) {
			return nil
		}
		return objkey.Wrap(kind, "delete", key, mapErr(err))
	}
	if b.info(key, a).LegalHold || (a.Retention != nil && a.Retention.RetainUntil.After(b.now())) {
		return objkey.Wrap(kind, "delete", key, storage.ErrImmutable)
	}
	if err := obj.Delete(ctx); err != nil && !errors.Is(mapErr(err), storage.ErrNotFound) {
		return objkey.Wrap(kind, "delete", key, mapErr(err))
	}
	return nil
}

// SetRetention implements storage.Immutable.
func (b *Backend) SetRetention(ctx context.Context, key string, mode storage.RetentionMode, until time.Time) error {
	obj, err := b.object(key)
	if err != nil {
		return objkey.Wrap(kind, "set retention", key, err)
	}
	if !b.retention {
		return objkey.Wrap(kind, "set retention", key, storage.ErrNotSupported)
	}
	_, err = obj.Update(ctx, gstorage.ObjectAttrsToUpdate{Retention: &gstorage.ObjectRetention{Mode: gcsMode(mode), RetainUntil: until.UTC()}})
	return objkey.Wrap(kind, "set retention", key, mapErr(err))
}

// SetLegalHold implements storage.Immutable.
func (b *Backend) SetLegalHold(ctx context.Context, key string, on bool) error {
	obj, err := b.object(key)
	if err != nil {
		return objkey.Wrap(kind, "set legal hold", key, err)
	}
	_, err = obj.Update(ctx, gstorage.ObjectAttrsToUpdate{TemporaryHold: on})
	return objkey.Wrap(kind, "set legal hold", key, mapErr(err))
}

// Close implements storage.Backend.
func (b *Backend) Close() error { return b.client.Close() }
