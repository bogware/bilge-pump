package kopia

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/kopia/kopia/repo/blob"
	"github.com/kopia/kopia/repo/blob/azure"
	"github.com/kopia/kopia/repo/blob/filesystem"
	"github.com/kopia/kopia/repo/blob/gcs"
	"github.com/kopia/kopia/repo/blob/rclone"
	"github.com/kopia/kopia/repo/blob/s3"
	"github.com/kopia/kopia/repo/blob/sftp"
	"github.com/kopia/kopia/repo/blob/throttling"
	"github.com/kopia/kopia/repo/blob/webdav"
	"golang.org/x/crypto/ssh"

	"github.com/bogware/bilge-pump/internal/config"
)

// SubPrefix is the folder (below the destination prefix) holding kopia's
// blobs. The destination prefix itself also holds bilge-pump/keyring.json, so the
// two never collide.
const SubPrefix = "kopia"

// secretFunc resolves secret references.
type secretFunc func(ctx context.Context, ref config.SecretRef) (string, error)

// storageResult is a kopia blob storage plus warnings about configuration
// settings the kopia driver cannot honour.
type storageResult struct {
	st       blob.Storage
	warnings []string
}

// joinPrefix returns "<prefix>/kopia/" in object-key form (always ends with
// a slash) for prefix-based object stores.
func joinPrefix(prefix string) string {
	p := strings.Trim(strings.ReplaceAll(prefix, "\\", "/"), "/")
	if p == "" {
		return SubPrefix + "/"
	}
	return p + "/" + SubPrefix + "/"
}

// joinPath returns the kopia directory below a filesystem-like base path.
func joinPath(base, prefix string) string {
	p := strings.Trim(strings.ReplaceAll(prefix, "\\", "/"), "/")
	if p == "" {
		return path.Join(base, SubPrefix)
	}
	return path.Join(base, p, SubPrefix)
}

func limits(d config.Destination) throttling.Limits {
	var l throttling.Limits
	if d.UploadLimitMBps > 0 {
		l.UploadBytesPerSecond = d.UploadLimitMBps * 1024 * 1024
	}
	return l
}

// openStorage maps a bilge-pump destination storage config onto a kopia blob
// storage driver. isCreate allows drivers to create missing directories.
func openStorage(ctx context.Context, d config.Destination, secrets secretFunc, isCreate bool) (*storageResult, error) {
	res := &storageResult{}
	sc := d.Storage
	lim := limits(d)
	resolve := func(r config.SecretRef) (string, error) {
		if r == "" {
			return "", nil
		}
		if secrets == nil {
			return "", errors.New("secret resolver not configured")
		}
		return secrets(ctx, r)
	}

	var (
		st  blob.Storage
		err error
	)
	switch sc.Type {
	case "filesystem":
		if sc.Filesystem == nil || sc.Filesystem.Path == "" {
			return nil, errors.New("filesystem.path is required")
		}
		p := filepath.Join(sc.Filesystem.Path, filepath.FromSlash(strings.TrimPrefix(joinPath("", sc.Prefix), "/")))
		if isCreate {
			if err := os.MkdirAll(p, 0o700); err != nil {
				return nil, fmt.Errorf("creating repository directory: %w", err)
			}
		}
		o := &filesystem.Options{Path: p, FileMode: 0o600, DirectoryMode: 0o700}
		o.Limits = lim
		if sc.Filesystem.ReadOnlyFiles {
			res.warnings = append(res.warnings, "filesystem.readOnlyFiles is not applied by the kopia format (kopia rewrites its own index blobs)")
		}
		st, err = filesystem.New(ctx, o, isCreate)

	case "s3":
		c := sc.S3
		if c == nil || c.Bucket == "" {
			return nil, errors.New("s3.bucket is required")
		}
		o := &s3.Options{
			BucketName:  c.Bucket,
			Prefix:      joinPrefix(sc.Prefix),
			Endpoint:    s3Endpoint(c),
			DoNotUseTLS: c.Insecure,
			Region:      c.Region,
			RoleARN:     c.RoleARN,
			SessionName: "bilge-pump",
		}
		o.Limits = lim
		if o.AccessKeyID, err = resolve(c.AccessKeyID); err != nil {
			return nil, err
		}
		if o.SecretAccessKey, err = resolve(c.SecretAccessKey); err != nil {
			return nil, err
		}
		if o.SessionToken, err = resolve(c.SessionToken); err != nil {
			return nil, err
		}
		if o.AccessKeyID == "" {
			// Kopia's own chain misses shared config files, profiles and SSO.
			cr, ok, warn := awsChainCredentials(ctx, c)
			if ok {
				o.AccessKeyID, o.SecretAccessKey, o.SessionToken = cr.AccessKeyID, cr.SecretAccessKey, cr.SessionToken
			}
			if warn != "" {
				res.warnings = append(res.warnings, warn)
			}
		}
		if c.ExternalID != "" {
			res.warnings = append(res.warnings, "s3.externalId is not supported by the kopia format")
		}
		if c.StorageClass != "" {
			res.warnings = append(res.warnings, "s3.storageClass is not supported by the kopia format; use a bucket lifecycle rule instead")
		}
		if c.SSE != "" {
			res.warnings = append(res.warnings, "s3.sse is not applied by the kopia format; enable default bucket encryption instead (kopia data is client-side encrypted regardless)")
		}
		// Path vs virtual-host addressing is auto-detected by kopia's minio
		// client, so s3.usePathStyle needs no mapping.
		st, err = s3.New(ctx, o, isCreate)

	case "azure":
		c := sc.Azure
		if c == nil || c.Container == "" {
			return nil, errors.New("azure.container is required")
		}
		o := &azure.Options{
			Container:      c.Container,
			Prefix:         joinPrefix(sc.Prefix),
			StorageAccount: c.AccountName,
			StorageDomain:  azureDomain(c),
		}
		o.Limits = lim
		if strings.HasPrefix(strings.ToLower(c.Endpoint), "http://") {
			o.DoNotUseTLS = true
		}
		a := c.Auth
		if !AzureAuthSupported(a.Method) {
			return nil, fmt.Errorf("azure auth method %q is not supported by the kopia format (supported: %s); use the bundle or archive format for managed identity, Azure CLI, default or connection-string authentication", a.Method, strings.Join(azureKopiaAuth, ", "))
		}
		switch a.Method {
		case "shared-key":
			if o.StorageKey, err = resolve(a.AccountKey); err != nil {
				return nil, err
			}
		case "sas":
			var sas string
			if sas, err = resolve(a.SASToken); err != nil {
				return nil, err
			}
			o.SASToken = strings.TrimPrefix(sas, "?")
		case "service-principal":
			o.TenantID, o.ClientID = a.TenantID, a.ClientID
			if o.ClientSecret, err = resolve(a.ClientSecret); err != nil {
				return nil, err
			}
		case "certificate":
			o.TenantID, o.ClientID = a.TenantID, a.ClientID
			if o.ClientCertificate, err = resolve(a.Certificate); err != nil {
				return nil, err
			}
			if a.CertificatePassword != "" {
				res.warnings = append(res.warnings, "azure certificate passwords are not supported by the kopia format; provide an unencrypted PEM certificate+key")
			}
		case "workload-identity":
			o.TenantID = firstNonEmpty(a.TenantID, os.Getenv("AZURE_TENANT_ID"))
			o.ClientID = firstNonEmpty(a.ClientID, os.Getenv("AZURE_CLIENT_ID"))
			o.AzureFederatedTokenFile = firstNonEmpty(a.FederatedTokenFile, os.Getenv("AZURE_FEDERATED_TOKEN_FILE"))
			if o.TenantID == "" || o.ClientID == "" || o.AzureFederatedTokenFile == "" {
				return nil, errors.New("azure workload-identity needs tenantId, clientId and federatedTokenFile (or AZURE_TENANT_ID / AZURE_CLIENT_ID / AZURE_FEDERATED_TOKEN_FILE)")
			}
		}
		st, err = azure.New(ctx, o, isCreate)

	case "gcs":
		c := sc.GCS
		if c == nil || c.Bucket == "" {
			return nil, errors.New("gcs.bucket is required")
		}
		o := &gcs.Options{BucketName: c.Bucket, Prefix: joinPrefix(sc.Prefix)}
		o.Limits = lim
		if c.Credentials != "" {
			var creds string
			if creds, err = resolve(c.Credentials); err != nil {
				return nil, err
			}
			if !json.Valid([]byte(creds)) {
				return nil, errors.New("gcs.credentials must resolve to service account JSON")
			}
			o.ServiceAccountCredentialJSON = json.RawMessage(creds)
		}
		if c.Endpoint != "" {
			res.warnings = append(res.warnings, "gcs.endpoint (emulators) is not supported by the kopia format")
		}
		if c.StorageClass != "" {
			res.warnings = append(res.warnings, "gcs.storageClass is not supported by the kopia format; set the bucket default storage class instead")
		}
		st, err = gcs.New(ctx, o, isCreate)

	case "sftp":
		c := sc.SFTP
		if c == nil || c.Host == "" {
			return nil, errors.New("sftp.host is required")
		}
		if c.InsecureIgnoreHostKey {
			return nil, errors.New("sftp.insecureIgnoreHostKey is not supported by the kopia format; provide sftp.knownHosts")
		}
		port := c.Port
		if port == 0 {
			port = 22
		}
		o := &sftp.Options{
			Path:           joinPath(c.Path, sc.Prefix),
			Host:           c.Host,
			Port:           port,
			Username:       c.Username,
			KnownHostsFile: c.KnownHosts,
		}
		o.Limits = lim
		if o.Password, err = resolve(c.Password); err != nil {
			return nil, err
		}
		if c.PrivateKey != "" {
			var key, pass string
			if key, err = resolve(c.PrivateKey); err != nil {
				return nil, err
			}
			if pass, err = resolve(c.PrivateKeyPassphrase); err != nil {
				return nil, err
			}
			if o.KeyData, err = decryptSSHKey(key, pass); err != nil {
				return nil, err
			}
		}
		st, err = sftp.New(ctx, o, isCreate)

	case "webdav":
		c := sc.WebDAV
		if c == nil || c.URL == "" {
			return nil, errors.New("webdav.url is required")
		}
		u, perr := url.Parse(c.URL)
		if perr != nil {
			return nil, fmt.Errorf("invalid webdav.url: %w", perr)
		}
		u.Path = joinPath(u.Path, sc.Prefix) + "/"
		o := &webdav.Options{URL: u.String(), Username: c.Username, AtomicWrites: true}
		o.Limits = lim
		if o.Password, err = resolve(c.Password); err != nil {
			return nil, err
		}
		st, err = webdav.New(ctx, o, isCreate)

	case "rclone":
		c := sc.Rclone
		if c == nil || c.Remote == "" {
			return nil, errors.New("rclone.remote is required")
		}
		remote := strings.TrimRight(c.Remote, "/")
		if p := strings.Trim(sc.Prefix, "/"); p != "" {
			remote += "/" + p
		}
		remote += "/" + SubPrefix
		o := &rclone.Options{RemotePath: remote, RCloneExe: c.Binary, AtomicWrites: true}
		o.Limits = lim
		if c.ConfigFile != "" {
			o.RCloneArgs = append(o.RCloneArgs, "--config", c.ConfigFile)
		}
		o.RCloneArgs = append(o.RCloneArgs, c.ExtraArgs...)
		st, err = rclone.New(ctx, o, isCreate)

	default:
		return nil, fmt.Errorf("storage type %q is not supported by the kopia format", sc.Type)
	}
	if err != nil {
		return nil, fmt.Errorf("opening %s storage: %w", sc.Type, err)
	}
	res.st = st
	return res, nil
}

// azureKopiaAuth lists the Azure auth methods kopia's Azure driver supports
// (kept in config so configuration validation rejects the others).
var azureKopiaAuth = config.KopiaAzureAuthMethods

// AzureAuthSupported reports whether the kopia format can authenticate to
// Azure Blob Storage with the given auth method.
func AzureAuthSupported(method string) bool {
	return slices.Contains(azureKopiaAuth, method)
}

// s3Endpoint returns the host[:port] form kopia (minio) expects.
func s3Endpoint(c *config.S3Storage) string {
	if c.Endpoint == "" {
		return "s3.amazonaws.com"
	}
	e := c.Endpoint
	if u, err := url.Parse(e); err == nil && u.Host != "" {
		return u.Host
	}
	return strings.TrimRight(e, "/")
}

// azureDomain derives kopia's StorageDomain from the configured endpoint or
// cloud. Kopia addresses accounts as ACCOUNT.DOMAIN.
func azureDomain(c *config.AzureStorage) string {
	if c.Endpoint != "" {
		if u, err := url.Parse(c.Endpoint); err == nil && u.Host != "" {
			host := u.Host
			if c.AccountName != "" && strings.HasPrefix(host, c.AccountName+".") {
				return strings.TrimPrefix(host, c.AccountName+".")
			}
			return host
		}
	}
	switch c.Auth.Cloud {
	case "AzureGovernment":
		return "blob.core.usgovcloudapi.net"
	case "AzureChina":
		return "blob.core.chinacloudapi.cn"
	default:
		return ""
	}
}

// decryptSSHKey returns key as an unencrypted OpenSSH PEM (kopia's sftp
// driver cannot handle passphrases).
func decryptSSHKey(key, passphrase string) (string, error) {
	if passphrase == "" {
		if _, err := ssh.ParseRawPrivateKey([]byte(key)); err != nil {
			return "", fmt.Errorf("parsing sftp private key: %w", err)
		}
		return key, nil
	}
	raw, err := ssh.ParseRawPrivateKeyWithPassphrase([]byte(key), []byte(passphrase))
	if err != nil {
		return "", fmt.Errorf("decrypting sftp private key: %w", err)
	}
	blk, err := ssh.MarshalPrivateKey(raw, "")
	if err != nil {
		return "", fmt.Errorf("re-encoding sftp private key: %w", err)
	}
	return string(pem.EncodeToMemory(blk)), nil
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}
