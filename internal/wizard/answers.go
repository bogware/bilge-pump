// Package wizard implements bilge-pump's interactive flows: `bilge-pump init` (build a
// configuration) and the restore wizard.
//
// Each flow is split into a pure part — answer structs and builder
// functions that turn answers into configuration or engine requests, fully
// unit tested — and a rendering part built with huh that only collects
// answers.
package wizard

import (
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/model"
)

// ErrAborted is returned when the user cancels a wizard.
var ErrAborted = errors.New("wizard aborted")

// SecretAnswer describes where a secret lives. Kind is one of: env, file,
// keyring, vault, aws-sm, aws-ssm, azure-kv, gcp-sm. Value is the scheme
// specific locator (variable name, path, service/account, ...).
type SecretAnswer struct {
	Kind  string
	Value string
}

// SecretKinds lists the supported secret locations with descriptions.
var SecretKinds = []struct{ Kind, Label string }{
	{"env", "Environment variable"},
	{"file", "File on disk"},
	{"keyring", "OS keychain (Keychain / Credential Manager / Secret Service)"},
	{"vault", "HashiCorp Vault KV (mount/path#field)"},
	{"aws-sm", "AWS Secrets Manager (secret-id[#json-field])"},
	{"aws-ssm", "AWS SSM Parameter Store (/parameter/name)"},
	{"azure-kv", "Azure Key Vault (vault-name/secret-name)"},
	{"gcp-sm", "Google Secret Manager (projects/p/secrets/s)"},
}

// Ref converts the answer into a config secret reference ("" if unset).
func (s SecretAnswer) Ref() config.SecretRef {
	v := strings.TrimSpace(s.Value)
	if v == "" || s.Kind == "" {
		return ""
	}
	return config.SecretRef(s.Kind + ":" + v)
}

// SourceAnswers configures one source.
type SourceAnswers struct {
	Name string
	Type string // github | azuredevops | plaingit

	// GitHub
	GitHubInstance    string // github.com | ghe.com | server
	GitHubHost        string // ghe.com subdomain, or server base URL / host
	GitHubAuth        string // app | token | device
	AppID             int64
	InstallationID    int64
	ClientID          string
	Secret            SecretAnswer // token (token/device) or private key (app)
	Enterprises       []string
	Organizations     []string
	Users             []string
	Repositories      []string
	AuthenticatedUser bool
	Gists             bool

	// Azure DevOps
	ADOInstance string // services | server
	ADOURL      string
	ADOAuth     string // pat | service-principal | managed-identity | workload-identity | azure-cli | default
	TenantID    string
	ADOClientID string
	ADOSecret   SecretAnswer // PAT or client secret
	ADOOrgs     []string
	ADOProjects []string

	// Plain git
	PlainURLs     []string
	PlainUsername string
	PlainSecret   SecretAnswer
	PlainSSHKey   SecretAnswer

	// Scope
	Include         []string
	Exclude         []string
	IncludeForks    bool
	IncludeArchived bool
}

// DestinationAnswers configures one destination.
type DestinationAnswers struct {
	Name        string
	StorageType string // filesystem | s3 | azure | gcs | sftp | webdav | rclone
	Format      string // kopia | bundle | archive | mirror | git-remote
	Prefix      string

	Path string // filesystem

	Bucket       string // s3 / gcs
	Region       string
	Endpoint     string
	UsePathStyle bool
	S3AccessKey  SecretAnswer
	S3SecretKey  SecretAnswer

	AccountName string // azure
	Container   string
	AzureAuth   string // default | managed-identity | shared-key | sas | service-principal
	AzureSecret SecretAnswer

	GCSCredentials SecretAnswer

	SFTPHost       string
	SFTPPort       int
	SFTPUser       string
	SFTPPath       string
	SFTPKnownHosts string
	SFTPKey        SecretAnswer

	WebDAVURL      string
	WebDAVUser     string
	WebDAVPassword SecretAnswer

	RcloneRemote string

	GitRemoteURLTemplate string
	GitRemoteUsername    string
	GitRemotePassword    SecretAnswer

	// Encryption: passphrase | aws-kms | azure-keyvault | gcp-kms | vault-transit | age | none
	Encryption       string
	Passphrase       SecretAnswer
	KeyID            string
	KMSRegion        string
	VaultAddress     string
	VaultToken       SecretAnswer
	AgeRecipients    []string
	EscrowRecipients []string // optional extra age wrapper (break-glass)

	Compression        string // zstd | gzip | s2 | none
	Immutability       string // none | governance | compliance
	ImmutabilityPeriod string // e.g. 30d
}

// NotificationAnswers configures one notifier.
type NotificationAnswers struct {
	Name         string
	Type         string       // slack | teams | email | sns | webhook | pagerduty
	Secret       SecretAnswer // webhook URL (slack/teams), signing secret (webhook), routing key (pagerduty), SMTP password (email)
	URL          string       // webhook URL (generic webhook)
	SMTPHost     string
	SMTPPort     int
	SMTPUsername string
	From         string
	To           []string
	On           []string
	TopicARN     string // sns
}

// InitAnswers holds everything the init wizard collects.
type InitAnswers struct {
	Sources       []SourceAnswers
	Destinations  []DestinationAnswers
	Artifacts     []string // empty = defaults (all except opt-in kinds)
	PolicyName    string
	Retention     string // standard | compliance | minimal | custom
	CustomRetain  config.Retention
	Schedule      string // nightly | every-6h | hourly | custom | none
	CustomCron    string
	Timezone      string
	Fsck          bool
	Drill         bool
	DrillSchedule string
	DrillSample   int
	Notifications []NotificationAnswers
	Concurrency   int
}

// Retention presets.
var RetentionPresets = map[string]config.Retention{
	"standard":   {KeepDaily: 7, KeepWeekly: 4, KeepMonthly: 12, KeepYearly: 3, MinKeep: 3},
	"compliance": {KeepDaily: 30, KeepWeekly: 52, KeepMonthly: 84, KeepYearly: 7, MinKeep: 7},
	"minimal":    {KeepLast: 3},
}

// SchedulePresets maps preset names to cron specs.
var SchedulePresets = map[string]string{
	"nightly":  "0 2 * * *",
	"every-6h": "0 */6 * * *",
	"hourly":   "0 * * * *",
}

// DefaultDrillSchedule runs drills weekly on Sunday at 04:00.
const DefaultDrillSchedule = "0 4 * * 0"

func trimList(in []string) []string {
	var out []string
	for _, s := range in {
		for _, part := range strings.Split(s, ",") {
			if p := strings.TrimSpace(part); p != "" {
				out = append(out, p)
			}
		}
	}
	return out
}

// githubAPIURL derives the API URL from the instance answers.
func githubAPIURL(s SourceAnswers) (string, error) {
	switch s.GitHubInstance {
	case "", "github.com":
		return "", nil
	case "ghe.com":
		sub := strings.TrimSuffix(strings.TrimSpace(s.GitHubHost), ".ghe.com")
		if sub == "" {
			return "", errors.New("GitHub Enterprise Cloud with data residency needs the ghe.com subdomain")
		}
		return "https://api." + sub + ".ghe.com", nil
	case "server":
		h := strings.TrimRight(strings.TrimSpace(s.GitHubHost), "/")
		if h == "" {
			return "", errors.New("GitHub Enterprise Server needs a host or URL")
		}
		if !strings.Contains(h, "://") {
			h = "https://" + h
		}
		u, err := url.Parse(h)
		if err != nil || u.Host == "" {
			return "", fmt.Errorf("invalid GitHub Enterprise Server URL %q", s.GitHubHost)
		}
		return u.Scheme + "://" + u.Host + "/api/v3", nil
	default:
		return "", fmt.Errorf("unknown GitHub instance type %q", s.GitHubInstance)
	}
}

func buildSource(s SourceAnswers) (config.Source, error) {
	src := config.Source{Name: s.Name, Type: s.Type}
	switch s.Type {
	case "github":
		api, err := githubAPIURL(s)
		if err != nil {
			return src, err
		}
		g := &config.GitHubSource{
			APIURL:            api,
			Enterprises:       trimList(s.Enterprises),
			Organizations:     trimList(s.Organizations),
			Users:             trimList(s.Users),
			Repositories:      trimList(s.Repositories),
			AuthenticatedUser: s.AuthenticatedUser,
			Gists:             s.Gists,
		}
		switch s.GitHubAuth {
		case "app":
			g.Auth = config.GitHubAuth{Method: "app", AppID: s.AppID, InstallationID: s.InstallationID, PrivateKey: s.Secret.Ref()}
		case "device":
			// Device login stores a token; the config references it as a token.
			g.Auth = config.GitHubAuth{Method: "token", Token: s.Secret.Ref(), ClientID: s.ClientID}
		default:
			g.Auth = config.GitHubAuth{Method: "token", Token: s.Secret.Ref()}
		}
		src.GitHub = g
	case "azuredevops":
		z := &config.AzureDevOpsSource{
			Organizations: trimList(s.ADOOrgs),
			Projects:      trimList(s.ADOProjects),
		}
		if s.ADOInstance == "server" {
			z.URL = strings.TrimRight(strings.TrimSpace(s.ADOURL), "/")
		}
		a := config.AzureAuth{Method: s.ADOAuth}
		switch s.ADOAuth {
		case "pat":
			a.Token = s.ADOSecret.Ref()
		case "service-principal":
			a.TenantID, a.ClientID, a.ClientSecret = s.TenantID, s.ADOClientID, s.ADOSecret.Ref()
		case "managed-identity", "workload-identity":
			a.ClientID = s.ADOClientID
			a.TenantID = s.TenantID
		}
		z.Auth = a
		src.AzureDevOps = z
	case "plaingit":
		pg := &config.PlainGitSource{}
		for _, u := range trimList(s.PlainURLs) {
			pg.Repositories = append(pg.Repositories, config.PlainGitRepo{
				URL:      u,
				Username: s.PlainUsername,
				Password: s.PlainSecret.Ref(),
				SSHKey:   s.PlainSSHKey.Ref(),
			})
		}
		src.PlainGit = pg
	default:
		return src, fmt.Errorf("unsupported source type %q", s.Type)
	}
	src.Scope = config.Scope{Include: trimList(s.Include), Exclude: trimList(s.Exclude)}
	if !s.IncludeForks {
		src.Scope.IncludeForks = config.Bool(false)
	}
	if !s.IncludeArchived {
		src.Scope.IncludeArchived = config.Bool(false)
	}
	return src, nil
}

func buildDestination(d DestinationAnswers) (config.Destination, error) {
	dst := config.Destination{Name: d.Name, Format: d.Format}
	if d.Format == "git-remote" {
		dst.GitRemote = &config.GitRemote{
			URLTemplate: d.GitRemoteURLTemplate,
			Username:    d.GitRemoteUsername,
			Password:    d.GitRemotePassword.Ref(),
		}
		dst.Encryption.Mode = "none"
		return dst, nil
	}
	st := config.Storage{Type: d.StorageType, Prefix: strings.Trim(d.Prefix, "/")}
	switch d.StorageType {
	case "filesystem":
		st.Filesystem = &config.FilesystemStorage{Path: d.Path}
	case "s3":
		st.S3 = &config.S3Storage{
			Bucket: d.Bucket, Region: d.Region, Endpoint: d.Endpoint, UsePathStyle: d.UsePathStyle,
			AccessKeyID: d.S3AccessKey.Ref(), SecretAccessKey: d.S3SecretKey.Ref(),
		}
	case "azure":
		auth := config.AzureAuth{Method: d.AzureAuth}
		switch d.AzureAuth {
		case "shared-key":
			auth.AccountKey = d.AzureSecret.Ref()
		case "sas":
			auth.SASToken = d.AzureSecret.Ref()
		case "connection-string":
			auth.ConnectionString = d.AzureSecret.Ref()
		}
		if auth.Method == "" {
			auth.Method = "default"
		}
		st.Azure = &config.AzureStorage{AccountName: d.AccountName, Container: d.Container, Endpoint: d.Endpoint, Auth: auth}
	case "gcs":
		st.GCS = &config.GCSStorage{Bucket: d.Bucket, Endpoint: d.Endpoint, Credentials: d.GCSCredentials.Ref()}
	case "sftp":
		st.SFTP = &config.SFTPStorage{Host: d.SFTPHost, Port: d.SFTPPort, Username: d.SFTPUser, Path: d.SFTPPath, KnownHosts: d.SFTPKnownHosts, PrivateKey: d.SFTPKey.Ref()}
	case "webdav":
		st.WebDAV = &config.WebDAVStorage{URL: d.WebDAVURL, Username: d.WebDAVUser, Password: d.WebDAVPassword.Ref()}
	case "rclone":
		st.Rclone = &config.RcloneStorage{Remote: d.RcloneRemote}
	default:
		return dst, fmt.Errorf("unsupported storage type %q", d.StorageType)
	}
	dst.Storage = st

	switch d.Encryption {
	case "none":
		dst.Encryption.Mode = "none"
	case "passphrase":
		dst.Encryption.Wrappers = []config.KeyWrapper{{Type: "passphrase", Passphrase: d.Passphrase.Ref()}}
	case "aws-kms", "gcp-kms":
		dst.Encryption.Wrappers = []config.KeyWrapper{{Type: d.Encryption, KeyID: d.KeyID, Region: d.KMSRegion}}
	case "azure-keyvault":
		dst.Encryption.Wrappers = []config.KeyWrapper{{Type: d.Encryption, KeyID: d.KeyID, Azure: &config.AzureAuth{Method: "default"}}}
	case "vault-transit":
		dst.Encryption.Wrappers = []config.KeyWrapper{{Type: d.Encryption, KeyID: d.KeyID, VaultAddress: d.VaultAddress, VaultToken: d.VaultToken.Ref()}}
	case "age":
		dst.Encryption.Wrappers = []config.KeyWrapper{{Type: "age", Recipients: trimList(d.AgeRecipients)}}
	default:
		return dst, fmt.Errorf("unsupported encryption choice %q", d.Encryption)
	}
	if esc := trimList(d.EscrowRecipients); len(esc) > 0 && d.Encryption != "none" {
		dst.Encryption.Wrappers = append(dst.Encryption.Wrappers, config.KeyWrapper{Type: "age", Recipients: esc})
	}
	if d.Compression != "" && d.Compression != config.DefaultCompression {
		dst.Compression.Algorithm = d.Compression
	}
	if d.Immutability != "" && d.Immutability != "none" {
		p, err := config.ParseDuration(d.ImmutabilityPeriod)
		if err != nil {
			return dst, fmt.Errorf("immutability period: %w", err)
		}
		dst.Immutability = config.Immutability{Mode: d.Immutability, Period: p}
	}
	return dst, nil
}

func buildNotifier(n NotificationAnswers) (config.Notifier, error) {
	out := config.Notifier{Name: n.Name, Type: n.Type, On: n.On}
	switch n.Type {
	case "slack":
		out.Slack = &config.SlackNotifier{WebhookURL: n.Secret.Ref()}
	case "teams":
		out.Teams = &config.TeamsNotifier{WebhookURL: n.Secret.Ref()}
	case "sns":
		out.SNS = &config.SNSNotifier{TopicARN: n.TopicARN}
	case "webhook":
		out.Webhook = &config.WebhookNotifier{URL: n.URL, Secret: n.Secret.Ref()}
	case "pagerduty":
		out.PagerDuty = &config.PagerDuty{RoutingKey: n.Secret.Ref()}
	case "email":
		out.Email = &config.EmailNotifier{Host: n.SMTPHost, Port: n.SMTPPort, Username: n.SMTPUsername, Password: n.Secret.Ref(), From: n.From, To: trimList(n.To)}
	default:
		return out, fmt.Errorf("unsupported notification type %q", n.Type)
	}
	return out, nil
}

// BuildConfig turns wizard answers into a minimal configuration (defaults
// are not written out) and validates it.
func BuildConfig(a InitAnswers) (*config.Config, error) {
	cfg := &config.Config{Version: config.CurrentVersion}
	if len(a.Sources) == 0 {
		return nil, errors.New("at least one source is required")
	}
	if len(a.Destinations) == 0 {
		return nil, errors.New("at least one destination is required")
	}
	pol := config.Policy{Name: a.PolicyName}
	if pol.Name == "" {
		pol.Name = "default"
	}
	for _, s := range a.Sources {
		src, err := buildSource(s)
		if err != nil {
			return nil, fmt.Errorf("source %s: %w", s.Name, err)
		}
		cfg.Sources = append(cfg.Sources, src)
		pol.Sources = append(pol.Sources, src.Name)
	}
	for _, d := range a.Destinations {
		dst, err := buildDestination(d)
		if err != nil {
			return nil, fmt.Errorf("destination %s: %w", d.Name, err)
		}
		cfg.Destinations = append(cfg.Destinations, dst)
		pol.Destinations = append(pol.Destinations, dst.Name)
	}
	if arts := trimList(a.Artifacts); len(arts) > 0 && !isDefaultArtifacts(arts) {
		pol.Artifacts.Include = arts
	}
	switch a.Retention {
	case "custom":
		pol.Retention = a.CustomRetain
	case "":
		pol.Retention = RetentionPresets["standard"]
	default:
		r, ok := RetentionPresets[a.Retention]
		if !ok {
			return nil, fmt.Errorf("unknown retention preset %q", a.Retention)
		}
		pol.Retention = r
	}
	switch a.Schedule {
	case "none", "":
	case "custom":
		pol.Schedule.Cron = strings.TrimSpace(a.CustomCron)
	default:
		spec, ok := SchedulePresets[a.Schedule]
		if !ok {
			return nil, fmt.Errorf("unknown schedule preset %q", a.Schedule)
		}
		pol.Schedule.Cron = spec
	}
	if pol.Schedule.Cron != "" && a.Timezone != "" && a.Timezone != "UTC" {
		pol.Schedule.Timezone = a.Timezone
	}
	if !a.Fsck {
		pol.Verify.Fsck = config.Bool(false)
	}
	if a.Drill {
		pol.Drill = config.Drill{Enabled: true, Schedule: a.DrillSchedule, SampleSize: a.DrillSample}
		if pol.Drill.Schedule == "" {
			pol.Drill.Schedule = DefaultDrillSchedule
		}
	}
	if a.Concurrency > 0 && a.Concurrency != config.DefaultConcurrency {
		pol.Concurrency = a.Concurrency
	}
	for _, n := range a.Notifications {
		nc, err := buildNotifier(n)
		if err != nil {
			return nil, fmt.Errorf("notification %s: %w", n.Name, err)
		}
		cfg.Notifications = append(cfg.Notifications, nc)
		pol.Notifications = append(pol.Notifications, nc.Name)
	}
	cfg.Policies = []config.Policy{pol}
	if err := ValidateConfig(cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

func isDefaultArtifacts(kinds []string) bool {
	def := model.DefaultArtifacts()
	if len(kinds) != len(def) {
		return false
	}
	for _, k := range kinds {
		if !def[model.ArtifactKind(k)] {
			return false
		}
	}
	return true
}

// ValidateConfig validates cfg exactly as `bilge-pump` will load it: it is
// serialized, parsed (defaults applied) and validated.
func ValidateConfig(cfg *config.Config) error {
	b, err := config.Marshal(cfg, config.JSON)
	if err != nil {
		return err
	}
	_, err = config.Parse(b, config.JSON)
	return err
}

// Render serializes cfg for writing to disk with a short header.
func Render(cfg *config.Config, enc config.Encoding) ([]byte, error) {
	b, err := config.Marshal(cfg, enc)
	if err != nil {
		return nil, err
	}
	var header string
	switch enc {
	case config.YAML:
		header = "# yaml-language-server: $schema=https://raw.githubusercontent.com/bogware/bilge-pump/main/schema/bilge-pump.schema.json\n" +
			"# Generated by `bilge-pump init`. Secrets are references (env:, file:, keyring:, ...), never values.\n" +
			"# Validate with `bilge-pump config validate`; see all defaults with `bilge-pump config show`.\n"
	case config.TOML:
		header = "# Generated by `bilge-pump init`. Secrets are references (env:, file:, keyring:, ...), never values.\n" +
			"# Validate with `bilge-pump config validate`; see all defaults with `bilge-pump config show`.\n"
	default:
		return b, nil
	}
	return append([]byte(header), b...), nil
}
