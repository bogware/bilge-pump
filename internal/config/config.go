// Package config defines the bilge-pump configuration model and loads it from
// YAML, TOML or JSON. All formats decode through JSON field names, so the
// same document structure applies to every format.
//
// Secret material is never stored in configuration. Fields of type SecretRef
// hold references such as "env:GITHUB_TOKEN" or "aws-sm:arn:...#token" that
// are resolved at runtime by internal/secret.
package config

// CurrentVersion is the configuration schema version.
const CurrentVersion = 1

// SecretRef references a secret value. Supported schemes:
//
//	env:NAME                         environment variable
//	file:/path/to/file               file contents (trailing newline trimmed)
//	keyring:service/account          OS keychain (macOS Keychain, Windows Credential Manager, Secret Service)
//	vault:mount/path#field           HashiCorp Vault KV v2
//	aws-sm:secret-id#json-field      AWS Secrets Manager (field optional)
//	aws-ssm:/parameter/name          AWS SSM Parameter Store (SecureString)
//	azure-kv:vault-name/secret-name  Azure Key Vault secret
//	gcp-sm:projects/p/secrets/s[/versions/v]  Google Secret Manager
//	plain:value                      literal value (discouraged; warns)
type SecretRef string

// Config is the root configuration document.
type Config struct {
	Version       int           `json:"version" jsonschema:"enum=1"`
	Workspace     Workspace     `json:"workspace,omitzero"`
	Git           Git           `json:"git,omitzero"`
	Sources       []Source      `json:"sources,omitempty"`
	Destinations  []Destination `json:"destinations,omitempty"`
	Policies      []Policy      `json:"policies,omitempty"`
	Notifications []Notifier    `json:"notifications,omitempty"`
	Server        Server        `json:"server,omitzero"`
	Telemetry     Telemetry     `json:"telemetry,omitzero"`
}

// Workspace configures local working directories.
type Workspace struct {
	// CacheDir holds persistent unit workspaces (git mirrors, metadata).
	// Default: OS user cache dir + "/bilge-pump".
	CacheDir string `json:"cacheDir,omitempty"`
	// TempDir is used for materializing snapshots during restore/verify.
	TempDir string `json:"tempDir,omitempty"`
	// MinFreeSpaceMB aborts runs when free space drops below this value.
	MinFreeSpaceMB int64 `json:"minFreeSpaceMB,omitempty"`
	// PruneUnusedAfter deletes workspaces for units not seen for this long.
	PruneUnusedAfter Duration `json:"pruneUnusedAfter,omitempty"`
}

// Git configures the git engine.
type Git struct {
	// Engine: "auto" (system git if available, else builtin), "system", "builtin".
	Engine string `json:"engine,omitempty" jsonschema:"enum=auto,enum=system,enum=builtin"`
	// Binary is the path to git (default: found on PATH).
	Binary string `json:"binary,omitempty"`
	// LFS enables Git LFS handling (requires git-lfs with the system engine).
	LFS *bool `json:"lfs,omitempty"`
	// Timeout per git operation (default 6h).
	Timeout Duration `json:"timeout,omitempty"`
	// ExtraConfig is passed as -c key=value to every git invocation.
	ExtraConfig map[string]string `json:"extraConfig,omitempty"`
	// SSHCommand overrides GIT_SSH_COMMAND.
	SSHCommand string `json:"sshCommand,omitempty"`
}

// ----------------------------------------------------------------------------
// Sources
// ----------------------------------------------------------------------------

// Source is a configured VCS provider instance.
type Source struct {
	Name string `json:"name"`
	// Type: github | azuredevops | gitlab | bitbucket | plaingit
	Type        string             `json:"type" jsonschema:"enum=github,enum=azuredevops,enum=gitlab,enum=bitbucket,enum=plaingit"`
	GitHub      *GitHubSource      `json:"github,omitempty"`
	AzureDevOps *AzureDevOpsSource `json:"azuredevops,omitempty"`
	GitLab      *GitLabSource      `json:"gitlab,omitempty"`
	Bitbucket   *BitbucketSource   `json:"bitbucket,omitempty"`
	PlainGit    *PlainGitSource    `json:"plaingit,omitempty"`
	Scope       Scope              `json:"scope,omitzero"`
	HTTP        HTTPClient         `json:"http,omitzero"`
	// RestoreOnly marks a source that is never backed up: it only supplies
	// credentials for restores (restore --to provider:NAME/...), such as a
	// GitHub App or a dedicated restore account. It lists no organizations,
	// projects or repositories and no policy may use it. The write guard
	// still refuses writes to anything another source backs up.
	RestoreOnly bool `json:"restoreOnly,omitempty"`
}

// HTTPClient tunes API access for a source.
type HTTPClient struct {
	// RequestsPerSecond caps the request rate (0 = provider default).
	RequestsPerSecond float64 `json:"requestsPerSecond,omitempty"`
	Burst             int     `json:"burst,omitempty"`
	// MaxRetries for transient errors and secondary rate limits (default 8).
	MaxRetries int `json:"maxRetries,omitempty"`
	// Timeout per request (default 2m).
	Timeout Duration `json:"timeout,omitempty"`
	// Proxy URL (default: environment HTTPS_PROXY).
	Proxy string `json:"proxy,omitempty"`
	// CABundle is a PEM file with extra trusted CAs (GHES / ADO Server).
	CABundle string `json:"caBundle,omitempty"`
	// InsecureSkipVerify disables TLS verification. Never use in production.
	InsecureSkipVerify bool `json:"insecureSkipVerify,omitempty"`
}

// GitHubSource configures github.com, GitHub Enterprise Cloud (incl. EMU and
// ghe.com data residency) or GitHub Enterprise Server.
type GitHubSource struct {
	// APIURL defaults to https://api.github.com. GHES: https://HOST/api/v3.
	// ghe.com: https://api.SUBDOMAIN.ghe.com.
	APIURL string `json:"apiUrl,omitempty"`
	// GraphQLURL defaults from APIURL.
	GraphQLURL string     `json:"graphqlUrl,omitempty"`
	Auth       GitHubAuth `json:"auth"`

	Enterprises   []string `json:"enterprises,omitempty"`
	Organizations []string `json:"organizations,omitempty"`
	Users         []string `json:"users,omitempty"`
	// Repositories lists explicit "owner/name" entries.
	Repositories []string `json:"repositories,omitempty"`
	// AuthenticatedUser includes repositories owned by the token's user.
	AuthenticatedUser bool `json:"authenticatedUser,omitempty"`
	// Gists backs up gists of the listed users (and the authenticated user).
	Gists bool `json:"gists,omitempty"`
}

// GitHubAuth selects GitHub credentials.
type GitHubAuth struct {
	// Method: token | app | device
	Method string    `json:"method" jsonschema:"enum=token,enum=app,enum=device"`
	Token  SecretRef `json:"token,omitempty"`
	// GitHub App authentication.
	AppID          int64     `json:"appId,omitempty"`
	InstallationID int64     `json:"installationId,omitempty"` // 0 = discover per org
	PrivateKey     SecretRef `json:"privateKey,omitempty"`     // PEM
	// ClientID for the OAuth device flow (wizard login).
	ClientID string `json:"clientId,omitempty"`
}

// AzureDevOpsSource configures Azure DevOps Services or Server.
type AzureDevOpsSource struct {
	// URL defaults to https://dev.azure.com. Server: https://HOST/tfs (collection appended).
	URL           string   `json:"url,omitempty"`
	Organizations []string `json:"organizations,omitempty"` // or collections for Server
	// Projects lists "organization/project".
	Projects []string `json:"projects,omitempty"`
	// Repositories lists "organization/project/repo".
	Repositories []string  `json:"repositories,omitempty"`
	Auth         AzureAuth `json:"auth"`
	// APIVersion defaults to 7.1.
	APIVersion string `json:"apiVersion,omitempty"`
}

// AzureAuth selects Azure / Entra ID credentials. Shared by Azure DevOps,
// Azure Blob storage and Azure Key Vault.
type AzureAuth struct {
	// Method: pat | service-principal | certificate | managed-identity |
	// workload-identity | azure-cli | default | shared-key | sas | connection-string
	Method       string    `json:"method"`
	Token        SecretRef `json:"token,omitempty"` // PAT
	TenantID     string    `json:"tenantId,omitempty"`
	ClientID     string    `json:"clientId,omitempty"`
	ClientSecret SecretRef `json:"clientSecret,omitempty"`
	// Certificate is a PEM/PFX containing the client certificate and key.
	Certificate         SecretRef `json:"certificate,omitempty"`
	CertificatePassword SecretRef `json:"certificatePassword,omitempty"`
	FederatedTokenFile  string    `json:"federatedTokenFile,omitempty"`
	// Storage-specific methods.
	AccountKey       SecretRef `json:"accountKey,omitempty"`
	SASToken         SecretRef `json:"sasToken,omitempty"`
	ConnectionString SecretRef `json:"connectionString,omitempty"`
	// Cloud: AzurePublic (default) | AzureGovernment | AzureChina
	Cloud string `json:"cloud,omitempty"`
}

// GitLabSource is reserved for the GitLab provider (not yet implemented).
type GitLabSource struct {
	URL    string    `json:"url,omitempty"`
	Token  SecretRef `json:"token,omitempty"`
	Groups []string  `json:"groups,omitempty"`
	Users  []string  `json:"users,omitempty"`
}

// BitbucketSource is reserved for the Bitbucket provider (not yet implemented).
type BitbucketSource struct {
	URL         string    `json:"url,omitempty"` // Cloud default; Data Center URL otherwise
	Username    string    `json:"username,omitempty"`
	AppPassword SecretRef `json:"appPassword,omitempty"`
	Token       SecretRef `json:"token,omitempty"`
	Workspaces  []string  `json:"workspaces,omitempty"`
	Projects    []string  `json:"projects,omitempty"`
}

// PlainGitSource backs up arbitrary git remotes (git data only).
type PlainGitSource struct {
	Repositories []PlainGitRepo `json:"repositories"`
}

// PlainGitRepo is one git remote.
type PlainGitRepo struct {
	// Name is "owner/name" used for the unit key (default derived from URL).
	Name     string    `json:"name,omitempty"`
	URL      string    `json:"url"`
	Username string    `json:"username,omitempty"`
	Password SecretRef `json:"password,omitempty"`
	// SSHKey is a private key for ssh:// or scp-like URLs.
	SSHKey           SecretRef `json:"sshKey,omitempty"`
	SSHKeyPassphrase SecretRef `json:"sshKeyPassphrase,omitempty"`
	// KnownHosts is a known_hosts file path; empty uses the user's default.
	KnownHosts string `json:"knownHosts,omitempty"`
	WikiURL    string `json:"wikiUrl,omitempty"`
}

// Scope filters discovered repositories. Patterns are matched against
// "owner/name" (Azure DevOps: "organization/project/name") using
// path.Match-style globs with ** support.
type Scope struct {
	Include       []string `json:"include,omitempty"`
	Exclude       []string `json:"exclude,omitempty"`
	IncludeRegex  []string `json:"includeRegex,omitempty"`
	ExcludeRegex  []string `json:"excludeRegex,omitempty"`
	Topics        []string `json:"topics,omitempty"`        // require any of these topics
	ExcludeTopics []string `json:"excludeTopics,omitempty"` // drop repos with any of these
	// Visibility filter: public, private, internal (empty = all).
	Visibility      []string `json:"visibility,omitempty"`
	IncludeForks    *bool    `json:"includeForks,omitempty"`    // default true
	IncludeArchived *bool    `json:"includeArchived,omitempty"` // default true
	IncludeEmpty    *bool    `json:"includeEmpty,omitempty"`    // default true
	IncludeDisabled *bool    `json:"includeDisabled,omitempty"` // default true
	// MaxSizeMB skips repositories larger than this (0 = unlimited).
	MaxSizeMB int64 `json:"maxSizeMB,omitempty"`
	// PushedWithin only includes repositories pushed within this duration.
	PushedWithin Duration `json:"pushedWithin,omitempty"`
}

// ----------------------------------------------------------------------------
// Destinations
// ----------------------------------------------------------------------------

// Destination is where and how snapshots are stored.
type Destination struct {
	Name string `json:"name"`
	// Format: kopia (default) | bundle | archive | mirror | git-remote
	Format       string       `json:"format,omitempty" jsonschema:"enum=kopia,enum=bundle,enum=archive,enum=mirror,enum=git-remote"`
	Storage      Storage      `json:"storage,omitzero"`
	Encryption   Encryption   `json:"encryption,omitzero"`
	Compression  Compression  `json:"compression,omitzero"`
	Immutability Immutability `json:"immutability,omitzero"`
	Bundle       BundleFormat `json:"bundle,omitzero"`
	Kopia        KopiaFormat  `json:"kopia,omitzero"`
	GitRemote    *GitRemote   `json:"gitRemote,omitempty"`
	// UploadLimitMBps throttles uploads (0 = unlimited).
	UploadLimitMBps float64 `json:"uploadLimitMBps,omitempty"`
}

// Storage selects and configures a storage backend.
type Storage struct {
	// Type: filesystem | s3 | azure | gcs | sftp | webdav | rclone
	Type string `json:"type" jsonschema:"enum=filesystem,enum=s3,enum=azure,enum=gcs,enum=sftp,enum=webdav,enum=rclone"`
	// Prefix is prepended to every key (a "folder" inside the bucket/container).
	Prefix     string             `json:"prefix,omitempty"`
	Filesystem *FilesystemStorage `json:"filesystem,omitempty"`
	S3         *S3Storage         `json:"s3,omitempty"`
	Azure      *AzureStorage      `json:"azure,omitempty"`
	GCS        *GCSStorage        `json:"gcs,omitempty"`
	SFTP       *SFTPStorage       `json:"sftp,omitempty"`
	WebDAV     *WebDAVStorage     `json:"webdav,omitempty"`
	Rclone     *RcloneStorage     `json:"rclone,omitempty"`
}

// FilesystemStorage stores objects as files (local disk, NAS, SMB/UNC paths).
type FilesystemStorage struct {
	Path string `json:"path"`
	// Fsync forces durable writes (default true).
	Fsync *bool `json:"fsync,omitempty"`
	// ReadOnlyFiles marks written files read-only (best-effort immutability).
	ReadOnlyFiles bool `json:"readOnlyFiles,omitempty"`
}

// S3Storage targets AWS S3 or any S3-compatible service.
type S3Storage struct {
	Bucket   string `json:"bucket"`
	Region   string `json:"region,omitempty"`
	Endpoint string `json:"endpoint,omitempty"` // MinIO, Wasabi, R2, B2, Ceph ...
	// UsePathStyle is needed by most S3-compatible services.
	UsePathStyle bool `json:"usePathStyle,omitempty"`
	// Credentials: explicit keys, or (when empty) the default AWS chain
	// (env, shared config/profile, web identity, ECS task role, IMDS).
	AccessKeyID     SecretRef `json:"accessKeyId,omitempty"`
	SecretAccessKey SecretRef `json:"secretAccessKey,omitempty"`
	SessionToken    SecretRef `json:"sessionToken,omitempty"`
	Profile         string    `json:"profile,omitempty"`
	RoleARN         string    `json:"roleArn,omitempty"`
	ExternalID      string    `json:"externalId,omitempty"`
	StorageClass    string    `json:"storageClass,omitempty"`
	// SSE: "" | AES256 | aws:kms | aws:kms:dsse
	SSE      string `json:"sse,omitempty"`
	KMSKeyID string `json:"kmsKeyId,omitempty"`
	// Insecure allows plain HTTP endpoints (local emulators only).
	Insecure bool `json:"insecure,omitempty"`
}

// AzureStorage targets Azure Blob Storage (or Azurite).
type AzureStorage struct {
	AccountName string    `json:"accountName"`
	Container   string    `json:"container"`
	Endpoint    string    `json:"endpoint,omitempty"` // default https://ACCOUNT.blob.core.windows.net
	Auth        AzureAuth `json:"auth,omitzero"`
	// AccessTier: Hot | Cool | Cold | Archive
	AccessTier string `json:"accessTier,omitempty"`
}

// GCSStorage targets Google Cloud Storage.
type GCSStorage struct {
	Bucket   string `json:"bucket"`
	Endpoint string `json:"endpoint,omitempty"` // emulator
	// Credentials JSON (service account / external account). Empty = ADC.
	Credentials  SecretRef `json:"credentials,omitempty"`
	ProjectID    string    `json:"projectId,omitempty"`
	StorageClass string    `json:"storageClass,omitempty"`
}

// SFTPStorage stores objects over SFTP.
type SFTPStorage struct {
	Host                 string    `json:"host"`
	Port                 int       `json:"port,omitempty"`
	Username             string    `json:"username"`
	Password             SecretRef `json:"password,omitempty"`
	PrivateKey           SecretRef `json:"privateKey,omitempty"`
	PrivateKeyPassphrase SecretRef `json:"privateKeyPassphrase,omitempty"`
	// KnownHosts is a known_hosts file path (required unless InsecureIgnoreHostKey).
	KnownHosts            string `json:"knownHosts,omitempty"`
	InsecureIgnoreHostKey bool   `json:"insecureIgnoreHostKey,omitempty"`
	Path                  string `json:"path"`
}

// WebDAVStorage stores objects on a WebDAV server.
type WebDAVStorage struct {
	URL      string    `json:"url"`
	Username string    `json:"username,omitempty"`
	Password SecretRef `json:"password,omitempty"`
}

// RcloneStorage delegates to rclone for any of its 70+ backends.
type RcloneStorage struct {
	// Remote is an rclone path, e.g. "mydrive:backups/bilge-pump".
	Remote     string   `json:"remote"`
	Binary     string   `json:"binary,omitempty"`
	ConfigFile string   `json:"configFile,omitempty"`
	ExtraArgs  []string `json:"extraArgs,omitempty"`
}

// Encryption configures client-side encryption.
type Encryption struct {
	// Mode: "age" (default) or "none".
	Mode     string       `json:"mode,omitempty" jsonschema:"enum=age,enum=none"`
	Wrappers []KeyWrapper `json:"wrappers,omitempty"`
}

// KeyWrapper protects the destination's data identity. Any one configured
// wrapper can unlock the keyring.
type KeyWrapper struct {
	// Type: passphrase | age | aws-kms | azure-keyvault | gcp-kms | vault-transit
	Type string `json:"type" jsonschema:"enum=passphrase,enum=age,enum=aws-kms,enum=azure-keyvault,enum=gcp-kms,enum=vault-transit"`
	// Passphrase for type=passphrase.
	Passphrase SecretRef `json:"passphrase,omitempty"`
	// Recipients (age1... public keys) for type=age; Identity (AGE-SECRET-KEY-1...)
	// is needed only to unlock with this wrapper.
	Recipients []string  `json:"recipients,omitempty"`
	Identity   SecretRef `json:"identity,omitempty"`
	// KeyID: AWS key ARN/alias, Azure key URL, GCP key resource name, Vault transit key name.
	KeyID  string `json:"keyId,omitempty"`
	Region string `json:"region,omitempty"`
	// Azure Key Vault auth.
	Azure *AzureAuth `json:"azure,omitempty"`
	// GCP credentials JSON (empty = ADC).
	GCPCredentials SecretRef `json:"gcpCredentials,omitempty"`
	// Vault Transit.
	VaultAddress   string    `json:"vaultAddress,omitempty"`
	VaultToken     SecretRef `json:"vaultToken,omitempty"`
	VaultMount     string    `json:"vaultMount,omitempty"` // default "transit"
	VaultNamespace string    `json:"vaultNamespace,omitempty"`
}

// Compression configures payload compression.
type Compression struct {
	// Algorithm: zstd (default) | gzip | s2 | none
	Algorithm string `json:"algorithm,omitempty" jsonschema:"enum=zstd,enum=gzip,enum=s2,enum=none"`
	// Level: algorithm specific; 0 = default.
	Level int `json:"level,omitempty"`
}

// Immutability configures WORM protection of written objects.
type Immutability struct {
	// Mode: none (default) | governance | compliance
	Mode string `json:"mode,omitempty" jsonschema:"enum=none,enum=governance,enum=compliance"`
	// Period each snapshot is locked for after it is written.
	Period Duration `json:"period,omitempty"`
	// LegalHold places a legal hold on every new snapshot.
	LegalHold bool `json:"legalHold,omitempty"`
	// ExtendOnRetain extends locks of snapshots retained by policy so they
	// stay protected for as long as they are kept. The object locks of the
	// kopia format are always renewed while its data is stored.
	ExtendOnRetain bool `json:"extendOnRetain,omitempty"`
}

// BundleFormat tunes the bundle format.
type BundleFormat struct {
	// FullEvery forces a full bundle after this many incrementals (default 30).
	FullEvery int `json:"fullEvery,omitempty"`
	// FullInterval forces a full bundle when the last full is older (default 30d).
	FullInterval Duration `json:"fullInterval,omitempty"`
}

// KopiaFormat tunes the kopia format.
type KopiaFormat struct {
	// Hash / encryption / splitter algorithms used at repository creation.
	Hash       string `json:"hash,omitempty"`
	Encryption string `json:"encryption,omitempty"`
	Splitter   string `json:"splitter,omitempty"`
	// ECCOverheadPercent enables Reed-Solomon error correction (0 = off).
	ECCOverheadPercent int `json:"eccOverheadPercent,omitempty"`
	// CacheDir for kopia metadata caches (default: workspace cache).
	CacheDir string `json:"cacheDir,omitempty"`
	// MaintenanceInterval for quick maintenance (default 1h) and full (24h).
	QuickMaintenance Duration `json:"quickMaintenance,omitempty"`
	FullMaintenance  Duration `json:"fullMaintenance,omitempty"`
}

// GitRemote configures the git-remote replica format.
type GitRemote struct {
	// URLTemplate builds the target URL. Placeholders: {host} {owner} {name}
	// {owner_path} (owner with "/" replaced by "-").
	URLTemplate string    `json:"urlTemplate"`
	Username    string    `json:"username,omitempty"`
	Password    SecretRef `json:"password,omitempty"`
	SSHKey      SecretRef `json:"sshKey,omitempty"`
	// CreateWith names a configured source used to create missing target
	// repositories through the provider API.
	CreateWith string `json:"createWith,omitempty"`
	// TargetOwner overrides the owner used with CreateWith.
	TargetOwner string `json:"targetOwner,omitempty"`
	// IncludePullRefs pushes refs/pull/* as refs/bilge-pump/pull/* (default false).
	IncludePullRefs bool `json:"includePullRefs,omitempty"`
	// AllowCommitReferences pushes history whose commit messages reference
	// issues in other repositories (GitHub) or work items (Azure Repos,
	// where commit mention linking could not be turned off) on the
	// replica's server. By default such a replica is refused: the server
	// would add events or links to those items, typically in the source.
	AllowCommitReferences bool `json:"allowCommitReferences,omitempty"`
}

// ----------------------------------------------------------------------------
// Policies
// ----------------------------------------------------------------------------

// Policy ties sources to destinations with schedule, retention and checks.
type Policy struct {
	Name         string            `json:"name"`
	Description  string            `json:"description,omitempty"`
	Sources      []string          `json:"sources"`
	Destinations []string          `json:"destinations"`
	Schedule     Schedule          `json:"schedule,omitzero"`
	Artifacts    ArtifactSelection `json:"artifacts,omitzero"`
	Incremental  Incremental       `json:"incremental,omitzero"`
	Retention    Retention         `json:"retention,omitzero"`
	Verify       Verify            `json:"verify,omitzero"`
	Drill        Drill             `json:"drill,omitzero"`
	// Concurrency is the number of units processed in parallel (default 4).
	Concurrency int `json:"concurrency,omitempty"`
	// UnitTimeout bounds a single unit (default 6h); RunTimeout a whole run (0 = none).
	UnitTimeout Duration `json:"unitTimeout,omitempty"`
	RunTimeout  Duration `json:"runTimeout,omitempty"`
	// Retries per unit for transient failures (default 2).
	Retries int `json:"retries,omitempty"`
	// Notifications names notifiers to use for this policy.
	Notifications []string          `json:"notifications,omitempty"`
	Tags          map[string]string `json:"tags,omitempty"`
}

// Schedule configures when a policy runs (daemon / server mode).
type Schedule struct {
	// Cron expression (5 fields, or 6 with seconds) or @hourly/@daily/@every 6h.
	Cron     string `json:"cron,omitempty"`
	Timezone string `json:"timezone,omitempty"` // IANA name, default UTC
	// Jitter randomizes the start by up to this duration.
	Jitter  Duration `json:"jitter,omitempty"`
	Enabled *bool    `json:"enabled,omitempty"` // default true when Cron is set
	// MissedRuns: "skip" (default) or "run-once" after downtime.
	MissedRuns string `json:"missedRuns,omitempty" jsonschema:"enum=skip,enum=run-once"`
}

// Incremental controls how runs treat repositories that have not changed.
type Incremental struct {
	// SkipUnchanged keeps the existing snapshot of a repository instead of
	// writing a new one when its refs and platform activity are the same as
	// when that snapshot was taken (default true).
	SkipUnchanged *bool `json:"skipUnchanged,omitempty"`
	// FullEvery captures every repository at least this often even when it
	// looks unchanged, to pick up changes platforms don't signal, such as
	// webhooks or permissions (default 168h). Refreshes are spread evenly
	// over the period. With immutability it is capped at half the lock
	// period, so the newest snapshot of a quiet repository stays locked.
	FullEvery Duration `json:"fullEvery,omitempty"`
}

// ArtifactSelection chooses artifact kinds. Empty Include = defaults (all
// except opt-in kinds such as packages).
type ArtifactSelection struct {
	Include []string `json:"include,omitempty"`
	Exclude []string `json:"exclude,omitempty"`
}

// Retention configures which snapshots are kept. A snapshot is kept if any
// rule keeps it. With no rules set, everything is kept; with any rule, the
// newest snapshot of each unit is always kept.
type Retention struct {
	KeepLast    int `json:"keepLast,omitempty"`
	KeepHourly  int `json:"keepHourly,omitempty"`
	KeepDaily   int `json:"keepDaily,omitempty"`
	KeepWeekly  int `json:"keepWeekly,omitempty"`
	KeepMonthly int `json:"keepMonthly,omitempty"`
	KeepYearly  int `json:"keepYearly,omitempty"`
	// KeepWithin keeps every snapshot newer than this.
	KeepWithin Duration `json:"keepWithin,omitempty"`
	// KeepWithin* keep the latest snapshot per bucket within the duration.
	KeepWithinHourly  Duration `json:"keepWithinHourly,omitempty"`
	KeepWithinDaily   Duration `json:"keepWithinDaily,omitempty"`
	KeepWithinWeekly  Duration `json:"keepWithinWeekly,omitempty"`
	KeepWithinMonthly Duration `json:"keepWithinMonthly,omitempty"`
	KeepWithinYearly  Duration `json:"keepWithinYearly,omitempty"`
	// KeepTags keeps snapshots having any of these tags ("key" or "key=value").
	KeepTags []string `json:"keepTags,omitempty"`
	// MinKeep is a floor: never keep fewer than this many snapshots per unit
	// (at least 1: the newest snapshot is always kept).
	MinKeep int `json:"minKeep,omitempty"`
	// Prune applies retention after each run (default true).
	Prune *bool `json:"prune,omitempty"`
	// Timezone used for calendar buckets (default UTC).
	Timezone string `json:"timezone,omitempty"`
}

// Verify configures integrity checks.
type Verify struct {
	// Fsck runs git fsck on workspaces before snapshotting (default true).
	Fsck *bool `json:"fsck,omitempty"`
	// AfterWrite reads back snapshot metadata and compares refs (default true).
	AfterWrite *bool `json:"afterWrite,omitempty"`
	// Schedule runs a full storage verification (cron).
	Schedule string `json:"schedule,omitempty"`
	// ReadDataPercent of content to read back during scheduled verify (default 10).
	ReadDataPercent float64 `json:"readDataPercent,omitempty"`
}

// Drill configures automated restore tests.
type Drill struct {
	Enabled  bool   `json:"enabled,omitempty"`
	Schedule string `json:"schedule,omitempty"` // cron
	// SampleSize units per drill (default 5); SamplePercent overrides if set.
	SampleSize    int     `json:"sampleSize,omitempty"`
	SamplePercent float64 `json:"samplePercent,omitempty"`
	// Target: local (default) or provider (restore into a sandbox org).
	Target       string `json:"target,omitempty" jsonschema:"enum=local,enum=provider"`
	TargetSource string `json:"targetSource,omitempty"`
	TargetOwner  string `json:"targetOwner,omitempty"`
	// Cleanup deletes drill restores afterwards (default true).
	Cleanup *bool `json:"cleanup,omitempty"`
	// ReportDir writes JSON/JUnit/Markdown reports here.
	ReportDir string `json:"reportDir,omitempty"`
	// MaxAge fails the drill if the latest snapshot is older (default 48h).
	MaxAge Duration `json:"maxAge,omitempty"`
}

// ----------------------------------------------------------------------------
// Notifications
// ----------------------------------------------------------------------------

// Notifier sends run events somewhere.
type Notifier struct {
	Name string `json:"name"`
	// Type: slack | teams | email | sns | webhook | pagerduty
	Type string `json:"type" jsonschema:"enum=slack,enum=teams,enum=email,enum=sns,enum=webhook,enum=pagerduty"`
	// On lists the events to send: success, failure, partial, warning,
	// drill-success, drill-failure, verify-failure, restore-success,
	// restore-failure, source-alert (default: failure, partial,
	// drill-failure, verify-failure, source-alert). Written as "events" in config files; "on" is accepted
	// as an alias (a bare YAML `on:` key, which YAML 1.1 reads as boolean
	// true, is handled too).
	On        []string         `json:"events,omitempty"`
	Slack     *SlackNotifier   `json:"slack,omitempty"`
	Teams     *TeamsNotifier   `json:"teams,omitempty"`
	Email     *EmailNotifier   `json:"email,omitempty"`
	SNS       *SNSNotifier     `json:"sns,omitempty"`
	Webhook   *WebhookNotifier `json:"webhook,omitempty"`
	PagerDuty *PagerDuty       `json:"pagerduty,omitempty"`
}

// SlackNotifier posts to a Slack incoming webhook.
type SlackNotifier struct {
	WebhookURL SecretRef `json:"webhookUrl"`
}

// TeamsNotifier posts an Adaptive Card to a Teams workflow / incoming webhook.
type TeamsNotifier struct {
	WebhookURL SecretRef `json:"webhookUrl"`
}

// EmailNotifier sends mail over SMTP.
type EmailNotifier struct {
	Host     string    `json:"host"`
	Port     int       `json:"port,omitempty"`
	Username string    `json:"username,omitempty"`
	Password SecretRef `json:"password,omitempty"`
	From     string    `json:"from"`
	To       []string  `json:"to"`
	// TLS: starttls (default) | tls | none
	TLS string `json:"tls,omitempty" jsonschema:"enum=starttls,enum=tls,enum=none"`
}

// SNSNotifier publishes to an Amazon SNS topic with the AWS credentials of
// the process (environment, profile or task role).
type SNSNotifier struct {
	TopicARN string `json:"topicArn"`
}

// WebhookNotifier POSTs JSON events, signed with HMAC-SHA256 when Secret is set.
type WebhookNotifier struct {
	URL     string               `json:"url"`
	Secret  SecretRef            `json:"secret,omitempty"`
	Headers map[string]SecretRef `json:"headers,omitempty"`
}

// PagerDuty triggers Events API v2 incidents.
type PagerDuty struct {
	RoutingKey SecretRef `json:"routingKey"`
	Severity   string    `json:"severity,omitempty"` // critical | error | warning | info
}

// ----------------------------------------------------------------------------
// Server
// ----------------------------------------------------------------------------

// Server configures `bilge-pump server`.
type Server struct {
	Listen    string `json:"listen,omitempty"`    // default :8080
	PublicURL string `json:"publicUrl,omitempty"` // external URL (OIDC redirects, links)
	TLS       *TLS   `json:"tls,omitempty"`
	Store     Store  `json:"store,omitzero"`
	// ConfigMode: file (GitOps; console is read-only) or database (editable).
	ConfigMode string `json:"configMode,omitempty" jsonschema:"enum=file,enum=database"`
	Auth       Auth   `json:"auth,omitzero"`
	// Workers is the number of concurrent jobs per instance (default 2).
	Workers int `json:"workers,omitempty"`
	// TrustedProxies are CIDRs whose X-Forwarded-* headers are honoured.
	TrustedProxies []string `json:"trustedProxies,omitempty"`
	// Scheduler disables the scheduler on this instance when false (for
	// API-only replicas). Default true.
	Scheduler *bool `json:"scheduler,omitempty"`
}

// TLS configures HTTPS termination in the server.
type TLS struct {
	CertFile string `json:"certFile"`
	KeyFile  string `json:"keyFile"`
}

// Store configures server state persistence.
type Store struct {
	// Driver: sqlite (default) | postgres
	Driver string `json:"driver,omitempty" jsonschema:"enum=sqlite,enum=postgres"`
	// Path for sqlite (default <cacheDir>/server.db).
	Path string `json:"path,omitempty"`
	// DSN for postgres, e.g. "env:BILGE_PUMP_DATABASE_URL".
	DSN SecretRef `json:"dsn,omitempty"`
}

// Auth configures server authentication.
type Auth struct {
	Local LocalAuth `json:"local,omitzero"`
	OIDC  *OIDC     `json:"oidc,omitempty"`
	// SessionSecret signs session cookies (32+ bytes). Generated and stored in
	// the database when empty.
	SessionSecret SecretRef `json:"sessionSecret,omitempty"`
	SessionTTL    Duration  `json:"sessionTtl,omitempty"` // default 12h
}

// LocalAuth configures local username/password accounts.
type LocalAuth struct {
	Enabled *bool `json:"enabled,omitempty"` // default true unless OIDC is configured
	// Bootstrap admin created on first start when no users exist.
	BootstrapAdmin         string    `json:"bootstrapAdmin,omitempty"`
	BootstrapAdminPassword SecretRef `json:"bootstrapAdminPassword,omitempty"`
}

// OIDC configures single sign-on.
type OIDC struct {
	Issuer       string    `json:"issuer"`
	ClientID     string    `json:"clientId"`
	ClientSecret SecretRef `json:"clientSecret,omitempty"`
	Scopes       []string  `json:"scopes,omitempty"`
	// GroupsClaim (default "groups") and the groups mapped to roles.
	GroupsClaim    string   `json:"groupsClaim,omitempty"`
	AdminGroups    []string `json:"adminGroups,omitempty"`
	OperatorGroups []string `json:"operatorGroups,omitempty"`
	ViewerGroups   []string `json:"viewerGroups,omitempty"`
	// DefaultRole for authenticated users in no mapped group ("" = deny).
	DefaultRole string `json:"defaultRole,omitempty"`
}

// ----------------------------------------------------------------------------
// Telemetry
// ----------------------------------------------------------------------------

// Telemetry configures logs, metrics and traces.
type Telemetry struct {
	Log     Log     `json:"log,omitzero"`
	Metrics Metrics `json:"metrics,omitzero"`
	Tracing Tracing `json:"tracing,omitzero"`
}

// Log configures structured logging.
type Log struct {
	Level  string `json:"level,omitempty" jsonschema:"enum=debug,enum=info,enum=warn,enum=error"`
	Format string `json:"format,omitempty" jsonschema:"enum=text,enum=json"`
	File   string `json:"file,omitempty"`
}

// Metrics configures Prometheus metrics.
type Metrics struct {
	Enabled bool `json:"enabled,omitempty"`
	// Listen exposes /metrics in daemon mode (server mode uses the server port).
	Listen string `json:"listen,omitempty"`
	// PushGateway pushes metrics at the end of one-shot CLI runs.
	PushGateway string `json:"pushGateway,omitempty"`
	// TextfileDir writes node_exporter textfile collector output.
	TextfileDir string `json:"textfileDir,omitempty"`
}

// Tracing configures OpenTelemetry tracing.
type Tracing struct {
	Enabled  bool   `json:"enabled,omitempty"`
	Endpoint string `json:"endpoint,omitempty"`
	// Protocol: grpc (default) | http
	Protocol    string               `json:"protocol,omitempty" jsonschema:"enum=grpc,enum=http"`
	Insecure    bool                 `json:"insecure,omitempty"`
	SampleRatio float64              `json:"sampleRatio,omitempty"`
	Headers     map[string]SecretRef `json:"headers,omitempty"`
}
