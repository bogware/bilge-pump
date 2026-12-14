// Package azure implements storage.Backend on Azure Blob Storage (and the
// Azurite emulator).
//
// Authentication supports shared keys, SAS tokens, connection strings and
// every Entra ID flow offered by azidentity (service principal secret or
// certificate, managed identity, workload identity, Azure CLI and the
// default chain), in the public, US Government and China clouds.
//
// Immutability uses version-level WORM: the container (or account) must have
// "version-level immutability support" enabled. Retention policies map to
// immutability policies (governance = Unlocked, compliance = Locked) and legal
// holds to blob legal holds. Policies are applied right after upload, so
// there is a brief window in which a new blob is not yet protected.
//
// Azure metadata names must be C# identifiers, so metadata keys are encoded
// reversibly (bilge-pump-codec -> bm_bilge_2dpump_2dcodec); values outside printable
// ASCII are percent-encoded.
package azure

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/cloud"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/policy"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/bloberror"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/blockblob"
	"github.com/Azure/azure-sdk-for-go/sdk/storage/azblob/container"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/storage"
	"github.com/bogware/bilge-pump/internal/storage/internal/objkey"
)

const kind = "azure"

const blockSize = 8 << 20

func init() {
	storage.Register(kind, func(ctx context.Context, name string, cfg config.Storage, secrets storage.SecretLookup) (storage.Backend, error) {
		if cfg.Azure == nil {
			return nil, errors.New("azure storage: azure section is required")
		}
		return New(ctx, name, cfg.Prefix, *cfg.Azure, secrets)
	})
}

// Backend is an Azure Blob container (below an optional prefix).
type Backend struct {
	name     string
	root     string
	cfg      config.AzureStorage
	cc       *container.Client
	worm     bool
	tier     *blob.AccessTier
	nowFn    func() time.Time
	lookupFn storage.SecretLookup
}

var (
	_ storage.Backend   = (*Backend)(nil)
	_ storage.Immutable = (*Backend)(nil)
)

// CloudConfig returns the azcore cloud configuration and blob endpoint
// suffix for a config cloud name.
func CloudConfig(name string) (cloud.Configuration, string, error) {
	switch strings.ToLower(name) {
	case "", "azurepublic", "public", "azurecloud":
		return cloud.AzurePublic, "core.windows.net", nil
	case "azuregovernment", "government", "usgovernment":
		return cloud.AzureGovernment, "core.usgovcloudapi.net", nil
	case "azurechina", "china":
		return cloud.AzureChina, "core.chinacloudapi.cn", nil
	}
	return cloud.Configuration{}, "", fmt.Errorf("unknown azure cloud %q (AzurePublic, AzureGovernment, AzureChina)", name)
}

// ContainerURL builds the container URL from the config.
func ContainerURL(cfg config.AzureStorage) (string, error) {
	_, suffix, err := CloudConfig(cfg.Auth.Cloud)
	if err != nil {
		return "", err
	}
	ep := strings.TrimRight(cfg.Endpoint, "/")
	if ep == "" {
		if cfg.AccountName == "" {
			return "", errors.New("azure storage: accountName or endpoint is required")
		}
		ep = fmt.Sprintf("https://%s.blob.%s", cfg.AccountName, suffix)
	}
	return ep + "/" + url.PathEscape(cfg.Container), nil
}

// TokenCredential builds an Entra ID credential for token-based auth
// methods. It is exported for reuse by other Azure integrations.
func TokenCredential(ctx context.Context, a config.AzureAuth, secrets storage.SecretLookup) (azcore.TokenCredential, error) {
	cc, _, err := CloudConfig(a.Cloud)
	if err != nil {
		return nil, err
	}
	co := azcore.ClientOptions{Cloud: cc}
	get := func(r config.SecretRef) (string, error) {
		if r == "" || secrets == nil {
			return "", nil
		}
		return secrets(ctx, string(r))
	}
	switch a.Method {
	case "service-principal":
		sec, err := get(a.ClientSecret)
		if err != nil {
			return nil, err
		}
		return azidentity.NewClientSecretCredential(a.TenantID, a.ClientID, sec, &azidentity.ClientSecretCredentialOptions{ClientOptions: co})
	case "certificate":
		data, err := get(a.Certificate)
		if err != nil {
			return nil, err
		}
		pw, err := get(a.CertificatePassword)
		if err != nil {
			return nil, err
		}
		var pwb []byte
		if pw != "" {
			pwb = []byte(pw)
		}
		certs, key, err := azidentity.ParseCertificates([]byte(data), pwb)
		if err != nil {
			return nil, fmt.Errorf("parsing client certificate: %w", err)
		}
		return azidentity.NewClientCertificateCredential(a.TenantID, a.ClientID, certs, key, &azidentity.ClientCertificateCredentialOptions{ClientOptions: co})
	case "managed-identity":
		o := &azidentity.ManagedIdentityCredentialOptions{ClientOptions: co}
		if a.ClientID != "" {
			o.ID = azidentity.ClientID(a.ClientID)
		}
		return azidentity.NewManagedIdentityCredential(o)
	case "workload-identity":
		return azidentity.NewWorkloadIdentityCredential(&azidentity.WorkloadIdentityCredentialOptions{
			ClientOptions: co, ClientID: a.ClientID, TenantID: a.TenantID, TokenFilePath: a.FederatedTokenFile,
		})
	case "azure-cli":
		return azidentity.NewAzureCLICredential(&azidentity.AzureCLICredentialOptions{TenantID: a.TenantID})
	case "default", "":
		return azidentity.NewDefaultAzureCredential(&azidentity.DefaultAzureCredentialOptions{ClientOptions: co, TenantID: a.TenantID})
	}
	return nil, fmt.Errorf("auth method %q does not use Entra ID tokens", a.Method)
}

// New connects to a container.
func New(ctx context.Context, name, prefix string, cfg config.AzureStorage, secrets storage.SecretLookup) (*Backend, error) {
	if cfg.Container == "" {
		return nil, errors.New("azure storage: container is required")
	}
	root, err := objkey.NormalizePrefix(prefix)
	if err != nil {
		return nil, err
	}
	cloudCfg, _, err := CloudConfig(cfg.Auth.Cloud)
	if err != nil {
		return nil, err
	}
	opts := &container.ClientOptions{ClientOptions: azcore.ClientOptions{
		Cloud:     cloudCfg,
		Retry:     policy.RetryOptions{MaxRetries: 8},
		Telemetry: policy.TelemetryOptions{ApplicationID: "bilge-pump"},
	}}
	get := func(r config.SecretRef) (string, error) {
		if r == "" || secrets == nil {
			return "", nil
		}
		return secrets(ctx, string(r))
	}
	var cc *container.Client
	switch cfg.Auth.Method {
	case "connection-string":
		cs, err := get(cfg.Auth.ConnectionString)
		if err != nil {
			return nil, err
		}
		cc, err = container.NewClientFromConnectionString(cs, cfg.Container, opts)
		if err != nil {
			return nil, objkey.Wrap(kind, "open", cfg.Container, err)
		}
	default:
		curl, err := ContainerURL(cfg)
		if err != nil {
			return nil, err
		}
		switch cfg.Auth.Method {
		case "shared-key":
			key, err := get(cfg.Auth.AccountKey)
			if err != nil {
				return nil, err
			}
			cred, err := container.NewSharedKeyCredential(cfg.AccountName, key)
			if err != nil {
				return nil, objkey.Wrap(kind, "open", cfg.Container, err)
			}
			cc, err = container.NewClientWithSharedKeyCredential(curl, cred, opts)
			if err != nil {
				return nil, objkey.Wrap(kind, "open", cfg.Container, err)
			}
		case "sas":
			sas, err := get(cfg.Auth.SASToken)
			if err != nil {
				return nil, err
			}
			cc, err = container.NewClientWithNoCredential(curl+"?"+strings.TrimPrefix(sas, "?"), opts)
			if err != nil {
				return nil, objkey.Wrap(kind, "open", cfg.Container, err)
			}
		default:
			tc, err := TokenCredential(ctx, cfg.Auth, secrets)
			if err != nil {
				return nil, objkey.Wrap(kind, "credentials", cfg.Container, err)
			}
			cc, err = container.NewClient(curl, tc, opts)
			if err != nil {
				return nil, objkey.Wrap(kind, "open", cfg.Container, err)
			}
		}
	}
	b := &Backend{name: name, root: root, cfg: cfg, cc: cc, nowFn: time.Now, lookupFn: secrets}
	if cfg.AccessTier != "" {
		t := blob.AccessTier(cfg.AccessTier)
		b.tier = &t
	}
	props, err := cc.GetProperties(ctx, nil)
	if err != nil {
		mapped := mapErr(err)
		if errors.Is(mapped, storage.ErrNotFound) {
			return nil, objkey.Wrap(kind, "open container", cfg.Container, fmt.Errorf("container does not exist: %w", mapped))
		}
		// SAS tokens scoped to blobs cannot read container properties; continue.
	} else if props.IsImmutableStorageWithVersioningEnabled != nil && *props.IsImmutableStorageWithVersioningEnabled {
		b.worm = true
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
		ObjectLock:    b.worm,
		LegalHold:     b.worm,
		Versioning:    b.worm,
		AtomicCreate:  true,
		RangeRead:     true,
		StorageClass:  true,
		ServerSideEnc: true, // always on in Azure Storage
	}
}

// Container exposes the container client (tests, diagnostics).
func (b *Backend) Container() *container.Client { return b.cc }

func (b *Backend) blobName(key string) (string, error) {
	if err := objkey.Validate(key); err != nil {
		return "", err
	}
	return b.root + EncodeBlobName(key), nil
}

// EncodeBlobName escapes the characters Azure Blob Storage alters in blob
// names: '\' is normalized to '/', and trailing dots of path segments are
// dropped by URL normalization. '%' is escaped to keep the mapping reversible.
func EncodeBlobName(key string) string {
	if !strings.ContainsAny(key, "%\\.") {
		return key
	}
	segs := strings.Split(key, "/")
	for i, seg := range segs {
		var sb strings.Builder
		for j := 0; j < len(seg); j++ {
			c := seg[j]
			switch {
			case c == '%' || c == '\\':
				fmt.Fprintf(&sb, "%%%02X", c)
			case c == '.' && strings.Trim(seg[j:], ".") == "":
				sb.WriteString("%2E") // trailing dot run
			default:
				sb.WriteByte(c)
			}
		}
		segs[i] = sb.String()
	}
	return strings.Join(segs, "/")
}

// DecodeBlobName reverses EncodeBlobName.
func DecodeBlobName(name string) (string, error) {
	return objkey.DecodePath(name)
}

// listPrefix returns a server-side prefix that is guaranteed to cover every
// encoded name whose decoded key starts with prefix.
func listPrefix(prefix string) string {
	dir, last := "", prefix
	if i := strings.LastIndexByte(prefix, '/'); i >= 0 {
		dir, last = prefix[:i+1], prefix[i+1:]
	}
	// The last (partial) segment may end in dots that are escaped only when
	// they turn out to be trailing; cut them off and filter client-side.
	last = strings.TrimRight(last, ".")
	enc := ""
	if dir != "" {
		enc = EncodeBlobName(strings.TrimSuffix(dir, "/")) + "/"
	}
	if last != "" {
		enc += strings.NewReplacer("%", "%25", "\\", "%5C").Replace(last)
	}
	return enc
}

func mapErr(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case bloberror.HasCode(err, bloberror.BlobNotFound, bloberror.ContainerNotFound, bloberror.ResourceNotFound):
		return objkey.Mark(storage.ErrNotFound, err)
	case bloberror.HasCode(err, bloberror.BlobAlreadyExists, bloberror.ConditionNotMet):
		return objkey.Mark(storage.ErrAlreadyExists, err)
	case bloberror.HasCode(err, bloberror.BlobImmutableDueToPolicy, "BlobImmutableDueToLegalHold", "ImmutableStorageWithVersioningNotEnabled"):
		if bloberror.HasCode(err, "ImmutableStorageWithVersioningNotEnabled") {
			return objkey.Mark(storage.ErrNotSupported, err)
		}
		return objkey.Mark(storage.ErrImmutable, err)
	}
	var re *azcore.ResponseError
	if errors.As(err, &re) {
		switch re.StatusCode {
		case http.StatusNotFound:
			return objkey.Mark(storage.ErrNotFound, err)
		case http.StatusPreconditionFailed:
			return objkey.Mark(storage.ErrAlreadyExists, err)
		}
	}
	return err
}

const metaPrefix = "bm_"

// EncodeMetaKey maps an arbitrary metadata key to a valid Azure name.
func EncodeMetaKey(k string) string {
	var sb strings.Builder
	sb.WriteString(metaPrefix)
	for _, c := range []byte(strings.ToLower(k)) {
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			sb.WriteByte(c)
		} else {
			fmt.Fprintf(&sb, "_%02x", c)
		}
	}
	return sb.String()
}

// DecodeMetaKey reverses EncodeMetaKey; ok is false for foreign keys.
func DecodeMetaKey(k string) (string, bool) {
	k = strings.ToLower(k)
	if !strings.HasPrefix(k, metaPrefix) {
		return "", false
	}
	k = k[len(metaPrefix):]
	var sb strings.Builder
	for i := 0; i < len(k); i++ {
		if k[i] == '_' && i+3 <= len(k) {
			if c, err := strconv.ParseUint(k[i+1:i+3], 16, 8); err == nil {
				sb.WriteByte(byte(c))
				i += 2
				continue
			}
		}
		sb.WriteByte(k[i])
	}
	return sb.String(), true
}

func encodeMetaValue(v string) string {
	for i := 0; i < len(v); i++ {
		if v[i] < 0x20 || v[i] > 0x7e {
			return "~u:" + url.PathEscape(v)
		}
	}
	if strings.HasPrefix(v, "~u:") {
		return "~u:" + url.PathEscape(v)
	}
	return v
}

func decodeMetaValue(v string) string {
	if strings.HasPrefix(v, "~u:") {
		if d, err := url.PathUnescape(v[3:]); err == nil {
			return d
		}
	}
	return v
}

func encodeMeta(m map[string]string) map[string]*string {
	if len(m) == 0 {
		return nil
	}
	out := make(map[string]*string, len(m))
	for k, v := range m {
		out[EncodeMetaKey(k)] = to.Ptr(encodeMetaValue(v))
	}
	return out
}

func decodeMeta(m map[string]*string) map[string]string {
	out := map[string]string{}
	for k, v := range m {
		if dk, ok := DecodeMetaKey(k); ok && v != nil {
			out[dk] = decodeMetaValue(*v)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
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
	name, err := b.blobName(key)
	if err != nil {
		return objkey.Wrap(kind, "put", key, err)
	}
	if err := ctx.Err(); err != nil {
		return objkey.Wrap(kind, "put", key, err)
	}
	if (!opts.RetainUntil.IsZero() || opts.LegalHold) && !b.worm {
		return objkey.Wrap(kind, "put", key, fmt.Errorf("container does not have version-level immutability enabled: %w", storage.ErrNotSupported))
	}
	uo := &blockblob.UploadStreamOptions{
		BlockSize:   blockSize,
		Concurrency: 4,
		Metadata:    encodeMeta(opts.Metadata),
		AccessTier:  b.tier,
	}
	if opts.StorageClass != "" {
		t := blob.AccessTier(opts.StorageClass)
		uo.AccessTier = &t
	}
	if opts.ContentType != "" {
		uo.HTTPHeaders = &blob.HTTPHeaders{BlobContentType: to.Ptr(opts.ContentType)}
	}
	if opts.IfNotExists {
		uo.AccessConditions = &blob.AccessConditions{ModifiedAccessConditions: &blob.ModifiedAccessConditions{IfNoneMatch: to.Ptr(azcore.ETagAny)}}
	}
	bb := b.cc.NewBlockBlobClient(name)
	if _, err := bb.UploadStream(ctx, ctxReader{ctx, r}, uo); err != nil {
		return objkey.Wrap(kind, "put", key, mapErr(err))
	}
	if !opts.RetainUntil.IsZero() {
		if err := b.SetRetention(ctx, key, opts.Retention, opts.RetainUntil); err != nil {
			return err
		}
	}
	if opts.LegalHold {
		if err := b.SetLegalHold(ctx, key, true); err != nil {
			return err
		}
	}
	return nil
}

// Get implements storage.Backend.
func (b *Backend) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	return b.GetRange(ctx, key, 0, -1)
}

// GetRange implements storage.Backend.
func (b *Backend) GetRange(ctx context.Context, key string, offset, length int64) (io.ReadCloser, error) {
	name, err := b.blobName(key)
	if err != nil {
		return nil, objkey.Wrap(kind, "get", key, err)
	}
	if length == 0 {
		if _, err := b.Stat(ctx, key); err != nil {
			return nil, err
		}
		return io.NopCloser(strings.NewReader("")), nil
	}
	o := &blob.DownloadStreamOptions{}
	if offset > 0 || length > 0 {
		o.Range = blob.HTTPRange{Offset: offset}
		if length > 0 {
			o.Range.Count = length
		}
	}
	resp, err := b.cc.NewBlobClient(name).DownloadStream(ctx, o)
	if err != nil {
		return nil, objkey.Wrap(kind, "get", key, mapErr(err))
	}
	return resp.NewRetryReader(ctx, &blob.RetryReaderOptions{MaxRetries: 3}), nil
}

// Stat implements storage.Backend.
func (b *Backend) Stat(ctx context.Context, key string) (storage.ObjectInfo, error) {
	name, err := b.blobName(key)
	if err != nil {
		return storage.ObjectInfo{}, objkey.Wrap(kind, "stat", key, err)
	}
	p, err := b.cc.NewBlobClient(name).GetProperties(ctx, nil)
	if err != nil {
		return storage.ObjectInfo{}, objkey.Wrap(kind, "stat", key, mapErr(err))
	}
	info := storage.ObjectInfo{
		Key:          key,
		Size:         deref(p.ContentLength),
		ModTime:      deref(p.LastModified),
		ContentType:  deref(p.ContentType),
		Metadata:     decodeMeta(p.Metadata),
		RetainUntil:  deref(p.ImmutabilityPolicyExpiresOn),
		LegalHold:    deref(p.LegalHold),
		StorageClass: deref(p.AccessTier),
	}
	if p.ETag != nil {
		info.ETag = strings.Trim(string(*p.ETag), `"`)
	}
	if info.ContentType == "application/octet-stream" {
		info.ContentType = "" // service default
	}
	if p.ImmutabilityPolicyMode != nil {
		switch *p.ImmutabilityPolicyMode {
		case blob.ImmutabilityPolicyModeLocked:
			info.Retention = storage.RetentionCompliance
		case blob.ImmutabilityPolicyModeUnlocked:
			info.Retention = storage.RetentionGovernance
		}
	}
	return info, nil
}

// List implements storage.Backend.
func (b *Backend) List(ctx context.Context, prefix string, fn func(storage.ObjectInfo) error) error {
	if err := objkey.ValidatePrefix(prefix); err != nil {
		return objkey.Wrap(kind, "list", prefix, err)
	}
	pager := b.cc.NewListBlobsFlatPager(&container.ListBlobsFlatOptions{Prefix: to.Ptr(b.root + listPrefix(prefix))})
	// Escaping can change lexical order, so collect and sort decoded keys.
	var items []storage.ObjectInfo
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return objkey.Wrap(kind, "list", prefix, mapErr(err))
		}
		for _, it := range page.Segment.BlobItems {
			if it.Name == nil {
				continue
			}
			key, derr := DecodeBlobName(strings.TrimPrefix(*it.Name, b.root))
			if derr != nil || !strings.HasPrefix(key, prefix) {
				continue
			}
			oi := storage.ObjectInfo{Key: key}
			if pr := it.Properties; pr != nil {
				oi.Size = deref(pr.ContentLength)
				oi.ModTime = deref(pr.LastModified)
				if pr.ETag != nil {
					oi.ETag = strings.Trim(string(*pr.ETag), `"`)
				}
				if pr.AccessTier != nil {
					oi.StorageClass = string(*pr.AccessTier)
				}
			}
			items = append(items, oi)
		}
	}
	return objkey.EmitSorted(items, fn)
}

// Delete implements storage.Backend.
//
// In containers with version-level immutability every write keeps the
// previous data as a blob version, so (like the S3 backend on Object Lock
// buckets) Delete removes every version of the blob and refuses with
// storage.ErrImmutable while any version is under an active immutability
// policy or legal hold. Deleting only the base blob would leave all versions
// behind, invisible to List but still billed. Other containers only delete
// the base blob, so account-level versioning keeps working as a safety net.
func (b *Backend) Delete(ctx context.Context, key string) error {
	name, err := b.blobName(key)
	if err != nil {
		return objkey.Wrap(kind, "delete", key, err)
	}
	bc := b.cc.NewBlobClient(name)
	if !b.worm {
		_, err = bc.Delete(ctx, &blob.DeleteOptions{DeleteSnapshots: to.Ptr(blob.DeleteSnapshotsOptionTypeInclude)})
		if err != nil && !errors.Is(mapErr(err), storage.ErrNotFound) {
			return objkey.Wrap(kind, "delete", key, mapErr(err))
		}
		return nil
	}
	vs, err := b.versions(ctx, name)
	if err != nil {
		return objkey.Wrap(kind, "delete", key, mapErr(err))
	}
	now := b.nowFn()
	hasCurrent := false
	for _, v := range vs {
		if v.locked(now) {
			return objkey.Wrap(kind, "delete", key, storage.ErrImmutable)
		}
		hasCurrent = hasCurrent || v.current
	}
	if hasCurrent {
		// The current version cannot be deleted by version ID; deleting the
		// base blob turns it into a previous version, removed below.
		_, err = bc.Delete(ctx, &blob.DeleteOptions{DeleteSnapshots: to.Ptr(blob.DeleteSnapshotsOptionTypeInclude)})
		if err != nil && !errors.Is(mapErr(err), storage.ErrNotFound) {
			return objkey.Wrap(kind, "delete", key, permissionHint(mapErr(err), "delete"))
		}
	}
	for _, v := range vs {
		if v.id == "" {
			continue
		}
		vc, err := bc.WithVersionID(v.id)
		if err != nil {
			return objkey.Wrap(kind, "delete", key, err)
		}
		if _, err := vc.Delete(ctx, nil); err != nil && !errors.Is(mapErr(err), storage.ErrNotFound) {
			return objkey.Wrap(kind, "delete", key, permissionHint(mapErr(err), "delete version"))
		}
	}
	return nil
}

// blobVersion is one version of a blob in a versioned container.
type blobVersion struct {
	id          string
	current     bool
	legalHold   bool
	policyUntil time.Time
}

func (v blobVersion) locked(now time.Time) bool {
	return v.legalHold || v.policyUntil.After(now)
}

// versions lists every version of the blob name with its protection state.
func (b *Backend) versions(ctx context.Context, name string) ([]blobVersion, error) {
	var out []blobVersion
	pager := b.cc.NewListBlobsFlatPager(&container.ListBlobsFlatOptions{
		Prefix:  to.Ptr(name),
		Include: container.ListBlobsInclude{Versions: true, ImmutabilityPolicy: true, LegalHold: true},
	})
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, it := range page.Segment.BlobItems {
			if it.Name == nil || *it.Name != name {
				continue
			}
			v := blobVersion{id: deref(it.VersionID), current: deref(it.IsCurrentVersion) || it.VersionID == nil}
			if pr := it.Properties; pr != nil {
				v.legalHold = deref(pr.LegalHold)
				v.policyUntil = deref(pr.ImmutabilityPolicyExpiresOn)
			}
			out = append(out, v)
		}
	}
	return out, nil
}

// permissionHint explains the role Azure needs when an immutability or
// version operation is refused for lack of a data action.
func permissionHint(err error, op string) error {
	if !bloberror.HasCode(err, bloberror.AuthorizationPermissionMismatch) {
		return err
	}
	switch op {
	case "delete version":
		return fmt.Errorf("%w (deleting blob versions needs Microsoft.Storage/storageAccounts/blobServices/containers/blobs/deleteBlobVersion/action, e.g. Storage Blob Data Owner; Storage Blob Data Contributor is not enough)", err)
	case "set retention", "set legal hold":
		return fmt.Errorf("%w (setting blob immutability policies and legal holds needs Storage Blob Data Owner or a custom role with Microsoft.Storage/storageAccounts/blobServices/containers/blobs/immutableStorage/runAsSuperUser/action; Storage Blob Data Contributor is not enough)", err)
	}
	return err
}

// SetRetention implements storage.Immutable.
func (b *Backend) SetRetention(ctx context.Context, key string, mode storage.RetentionMode, until time.Time) error {
	name, err := b.blobName(key)
	if err != nil {
		return objkey.Wrap(kind, "set retention", key, err)
	}
	if !b.worm {
		return objkey.Wrap(kind, "set retention", key, storage.ErrNotSupported)
	}
	setting := blob.ImmutabilityPolicySettingUnlocked
	if mode == storage.RetentionCompliance {
		setting = blob.ImmutabilityPolicySettingLocked
	}
	_, err = b.cc.NewBlobClient(name).SetImmutabilityPolicy(ctx, until.UTC(), &blob.SetImmutabilityPolicyOptions{Mode: &setting})
	if err != nil {
		return objkey.Wrap(kind, "set retention", key, permissionHint(mapErr(err), "set retention"))
	}
	return nil
}

// SetLegalHold implements storage.Immutable.
func (b *Backend) SetLegalHold(ctx context.Context, key string, on bool) error {
	name, err := b.blobName(key)
	if err != nil {
		return objkey.Wrap(kind, "set legal hold", key, err)
	}
	if !b.worm {
		return objkey.Wrap(kind, "set legal hold", key, storage.ErrNotSupported)
	}
	_, err = b.cc.NewBlobClient(name).SetLegalHold(ctx, on, nil)
	if err != nil {
		return objkey.Wrap(kind, "set legal hold", key, permissionHint(mapErr(err), "set legal hold"))
	}
	return nil
}

// Close implements storage.Backend.
func (b *Backend) Close() error { return nil }

func deref[T any](p *T) T {
	var zero T
	if p == nil {
		return zero
	}
	return *p
}
