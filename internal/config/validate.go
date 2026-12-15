package config

import (
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"
)

// ValidationError aggregates configuration problems.
type ValidationError struct {
	Problems []string
}

func (e *ValidationError) Error() string {
	return "invalid configuration:\n  - " + strings.Join(e.Problems, "\n  - ")
}

var nameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9._-]{0,62}[a-z0-9])?$`)

// KopiaAzureAuthMethods lists the Azure auth methods the kopia format's
// Azure driver supports.
var KopiaAzureAuthMethods = []string{"shared-key", "sas", "service-principal", "certificate", "workload-identity"}

// SecretSchemes lists valid SecretRef schemes.
var SecretSchemes = []string{"env", "file", "keyring", "vault", "aws-sm", "aws-ssm", "azure-kv", "gcp-sm", "plain"}

// ValidateSecretRef checks the syntax of a secret reference.
func ValidateSecretRef(r SecretRef) error {
	if r == "" {
		return nil
	}
	scheme, rest, ok := strings.Cut(string(r), ":")
	if !ok || rest == "" {
		return fmt.Errorf("secret reference must look like scheme:value (schemes: %s); literal secrets are not allowed in config — use env:, file:, keyring: or a secret manager", strings.Join(SecretSchemes, ", "))
	}
	for _, s := range SecretSchemes {
		if s == scheme {
			return nil
		}
	}
	return fmt.Errorf("unknown secret scheme %q (valid: %s)", scheme, strings.Join(SecretSchemes, ", "))
}

type validator struct{ problems []string }

func (v *validator) add(format string, args ...any) {
	v.problems = append(v.problems, fmt.Sprintf(format, args...))
}

func (v *validator) secret(path string, r SecretRef) {
	if err := ValidateSecretRef(r); err != nil {
		v.add("%s: %v", path, err)
	}
}

func (v *validator) name(kind, n string, seen map[string]bool) {
	if !nameRE.MatchString(n) {
		v.add("%s name %q must be lowercase alphanumeric with . _ - (max 64 chars)", kind, n)
	}
	if seen[n] {
		v.add("duplicate %s name %q", kind, n)
	}
	seen[n] = true
}

func oneOf(val string, allowed ...string) bool {
	for _, a := range allowed {
		if val == a {
			return true
		}
	}
	return false
}

// Validate checks structural and referential integrity.
func Validate(c *Config) error {
	v := &validator{}
	negativeDurations(v, reflect.ValueOf(c), "")
	if !oneOf(c.Git.Engine, "auto", "system", "builtin") {
		v.add("git.engine must be auto, system or builtin")
	}

	srcNames := map[string]bool{}
	for i, s := range c.Sources {
		p := fmt.Sprintf("sources[%d] (%s)", i, s.Name)
		v.name("source", s.Name, srcNames)
		switch s.Type {
		case "github":
			if s.GitHub == nil {
				v.add("%s: github section required", p)
				break
			}
			a := s.GitHub.Auth
			switch a.Method {
			case "token":
				if a.Token == "" {
					v.add("%s: github.auth.token required for method token", p)
				}
			case "app":
				if a.AppID == 0 || a.PrivateKey == "" {
					v.add("%s: github.auth.appId and privateKey required for method app", p)
				}
			case "device":
				if a.ClientID == "" {
					v.add("%s: github.auth.clientId required for method device", p)
				}
			default:
				v.add("%s: github.auth.method must be token, app or device", p)
			}
			v.secret(p+".github.auth.token", a.Token)
			v.secret(p+".github.auth.privateKey", a.PrivateKey)
			g := s.GitHub
			hasScope := len(g.Enterprises)+len(g.Organizations)+len(g.Users)+len(g.Repositories) > 0 || g.AuthenticatedUser || g.Gists
			switch {
			case s.RestoreOnly && hasScope:
				v.add("%s: a restoreOnly source is never backed up; remove its enterprises, organizations, users, repositories, authenticatedUser and gists", p)
			case !s.RestoreOnly && !hasScope:
				v.add("%s: github needs at least one of enterprises, organizations, users, repositories or authenticatedUser (or restoreOnly: true for a source used only to restore)", p)
			}
		case "azuredevops":
			if s.AzureDevOps == nil {
				v.add("%s: azuredevops section required", p)
				break
			}
			a := s.AzureDevOps
			hasScope := len(a.Organizations)+len(a.Projects)+len(a.Repositories) > 0
			switch {
			case s.RestoreOnly && hasScope:
				v.add("%s: a restoreOnly source is never backed up; remove its organizations, projects and repositories", p)
			case !s.RestoreOnly && !hasScope:
				v.add("%s: azuredevops needs organizations, projects or repositories (or restoreOnly: true for a source used only to restore)", p)
			}
			validateAzureAuth(v, p+".azuredevops.auth", a.Auth, "pat", "service-principal", "certificate", "managed-identity", "workload-identity", "azure-cli", "default")
		case "plaingit":
			if s.PlainGit == nil || len(s.PlainGit.Repositories) == 0 {
				v.add("%s: plaingit.repositories required", p)
				break
			}
			for j, r := range s.PlainGit.Repositories {
				if r.URL == "" {
					v.add("%s: plaingit.repositories[%d].url required", p, j)
				}
				v.secret(fmt.Sprintf("%s.plaingit.repositories[%d].password", p, j), r.Password)
				v.secret(fmt.Sprintf("%s.plaingit.repositories[%d].sshKey", p, j), r.SSHKey)
			}
		case "gitlab", "bitbucket":
			// Stub providers: accepted so configs can be prepared, rejected at run time.
		default:
			v.add("%s: unknown source type %q", p, s.Type)
		}
		if s.RestoreOnly && s.Type != "github" && s.Type != "azuredevops" {
			v.add("%s: restoreOnly is supported for github and azuredevops sources", p)
		}
		for _, re := range append(append([]string{}, s.Scope.IncludeRegex...), s.Scope.ExcludeRegex...) {
			if _, err := regexp.Compile(re); err != nil {
				v.add("%s: invalid scope regex %q: %v", p, re, err)
			}
		}
		for _, vis := range s.Scope.Visibility {
			if !oneOf(vis, "public", "private", "internal") {
				v.add("%s: scope.visibility values must be public, private or internal", p)
			}
		}
	}

	dstNames := map[string]bool{}
	for i, d := range c.Destinations {
		p := fmt.Sprintf("destinations[%d] (%s)", i, d.Name)
		v.name("destination", d.Name, dstNames)
		if !oneOf(d.Format, "kopia", "bundle", "archive", "mirror", "git-remote") {
			v.add("%s: unknown format %q", p, d.Format)
		}
		if d.Format == "kopia" && d.Storage.Azure != nil && !slices.Contains(KopiaAzureAuthMethods, d.Storage.Azure.Auth.Method) {
			v.add("%s: azure auth method %q is not supported by the kopia format (supported: %s); use the bundle or archive format for managed identity, Azure CLI, default or connection-string authentication", p, d.Storage.Azure.Auth.Method, strings.Join(KopiaAzureAuthMethods, ", "))
		}
		if d.Format == "git-remote" {
			if d.GitRemote == nil || d.GitRemote.URLTemplate == "" {
				v.add("%s: gitRemote.urlTemplate required for git-remote format", p)
			} else {
				v.secret(p+".gitRemote.password", d.GitRemote.Password)
				v.secret(p+".gitRemote.sshKey", d.GitRemote.SSHKey)
				if d.GitRemote.CreateWith != "" {
					if d.GitRemote.TargetOwner == "" {
						v.add("%s: gitRemote.targetOwner is required with createWith (replicas are never created in the source owner, where they would collide with the source repositories)", p)
					}
					if _, ok := c.Source(d.GitRemote.CreateWith); !ok {
						v.add("%s: gitRemote.createWith references unknown source %q", p, d.GitRemote.CreateWith)
					}
				}
			}
		} else {
			validateStorage(v, p+".storage", d.Storage)
		}
		switch d.Encryption.Mode {
		case "none":
		case "age":
			if d.Format != "git-remote" && len(d.Encryption.Wrappers) == 0 {
				v.add("%s: encryption mode age needs at least one wrapper (passphrase, age, aws-kms, azure-keyvault, gcp-kms, vault-transit), or set mode: none", p)
			}
		default:
			v.add("%s: encryption.mode must be age or none", p)
		}
		for j, w := range d.Encryption.Wrappers {
			wp := fmt.Sprintf("%s.encryption.wrappers[%d]", p, j)
			switch w.Type {
			case "passphrase":
				if w.Passphrase == "" {
					v.add("%s: passphrase required", wp)
				}
			case "age":
				if len(w.Recipients) == 0 {
					v.add("%s: recipients required", wp)
				}
				for _, r := range w.Recipients {
					if !strings.HasPrefix(r, "age1") {
						v.add("%s: recipient %q is not an age public key", wp, r)
					}
				}
			case "aws-kms", "gcp-kms":
				if w.KeyID == "" {
					v.add("%s: keyId required", wp)
				}
			case "azure-keyvault":
				if w.KeyID == "" {
					v.add("%s: keyId (key URL) required", wp)
				}
				if w.Azure != nil {
					validateAzureAuth(v, wp+".azure", *w.Azure, "service-principal", "certificate", "managed-identity", "workload-identity", "azure-cli", "default")
				}
			case "vault-transit":
				if w.KeyID == "" || w.VaultAddress == "" {
					v.add("%s: keyId and vaultAddress required", wp)
				}
			default:
				v.add("%s: unknown wrapper type %q", wp, w.Type)
			}
			v.secret(wp+".passphrase", w.Passphrase)
			v.secret(wp+".identity", w.Identity)
			v.secret(wp+".vaultToken", w.VaultToken)
			v.secret(wp+".gcpCredentials", w.GCPCredentials)
		}
		if d.Encryption.Mode == "none" && len(d.Encryption.Wrappers) > 0 {
			v.add("%s: encryption wrappers are set but mode is none", p)
		}
		if !oneOf(d.Compression.Algorithm, "zstd", "gzip", "s2", "none") {
			v.add("%s: compression.algorithm must be zstd, gzip, s2 or none", p)
		}
		switch d.Immutability.Mode {
		case "none":
		case "governance", "compliance":
			if d.Immutability.Period <= 0 {
				v.add("%s: immutability.period required for mode %s", p, d.Immutability.Mode)
			}
			if !oneOf(d.Storage.Type, "s3", "azure", "gcs", "filesystem") {
				v.add("%s: immutability is supported on s3, azure, gcs (and best-effort filesystem) storage, not %q", p, d.Storage.Type)
			}
		default:
			v.add("%s: immutability.mode must be none, governance or compliance", p)
		}
	}

	notifNames := map[string]bool{}
	for i, n := range c.Notifications {
		p := fmt.Sprintf("notifications[%d] (%s)", i, n.Name)
		v.name("notification", n.Name, notifNames)
		switch n.Type {
		case "slack":
			if n.Slack == nil || n.Slack.WebhookURL == "" {
				v.add("%s: slack.webhookUrl required", p)
			} else {
				v.secret(p+".slack.webhookUrl", n.Slack.WebhookURL)
			}
		case "teams":
			if n.Teams == nil || n.Teams.WebhookURL == "" {
				v.add("%s: teams.webhookUrl required", p)
			} else {
				v.secret(p+".teams.webhookUrl", n.Teams.WebhookURL)
			}
		case "email":
			if n.Email == nil || n.Email.Host == "" || n.Email.From == "" || len(n.Email.To) == 0 {
				v.add("%s: email.host, from and to required", p)
			} else {
				v.secret(p+".email.password", n.Email.Password)
			}
		case "sns":
			if n.SNS == nil || !strings.HasPrefix(n.SNS.TopicARN, "arn:") || strings.Count(n.SNS.TopicARN, ":") != 5 {
				v.add("%s: sns.topicArn must be the ARN of an SNS topic", p)
			}
		case "webhook":
			if n.Webhook == nil || n.Webhook.URL == "" {
				v.add("%s: webhook.url required", p)
			} else {
				v.secret(p+".webhook.secret", n.Webhook.Secret)
				for k, h := range n.Webhook.Headers {
					v.secret(p+".webhook.headers."+k, h)
				}
			}
		case "pagerduty":
			if n.PagerDuty == nil || n.PagerDuty.RoutingKey == "" {
				v.add("%s: pagerduty.routingKey required", p)
			} else {
				v.secret(p+".pagerduty.routingKey", n.PagerDuty.RoutingKey)
			}
		default:
			v.add("%s: unknown notification type %q", p, n.Type)
		}
		for _, ev := range n.On {
			if !oneOf(ev, Events...) {
				v.add("%s: unknown event %q (valid: %s)", p, ev, strings.Join(Events, ", "))
			}
		}
	}

	polNames := map[string]bool{}
	for i, pol := range c.Policies {
		p := fmt.Sprintf("policies[%d] (%s)", i, pol.Name)
		v.name("policy", pol.Name, polNames)
		if len(pol.Sources) == 0 {
			v.add("%s: at least one source required", p)
		}
		if len(pol.Destinations) == 0 {
			v.add("%s: at least one destination required", p)
		}
		for _, s := range pol.Sources {
			if src, ok := c.Source(s); !ok {
				v.add("%s: unknown source %q", p, s)
			} else if src.RestoreOnly {
				v.add("%s: source %q is restoreOnly and cannot be backed up", p, s)
			}
		}
		for _, d := range pol.Destinations {
			if _, ok := c.Destination(d); !ok {
				v.add("%s: unknown destination %q", p, d)
			}
		}
		for _, n := range pol.Notifications {
			if _, ok := c.Notifier(n); !ok {
				v.add("%s: unknown notification %q", p, n)
			}
		}
		if _, err := pol.Artifacts.ArtifactSet(); err != nil {
			v.add("%s: artifacts: %v", p, err)
		}
		if pol.Schedule.Timezone != "" {
			if _, err := time.LoadLocation(pol.Schedule.Timezone); err != nil {
				v.add("%s: schedule.timezone: %v", p, err)
			}
		}
		if pol.Retention.Timezone != "" {
			if _, err := time.LoadLocation(pol.Retention.Timezone); err != nil {
				v.add("%s: retention.timezone: %v", p, err)
			}
		}
		r := pol.Retention
		for _, n := range []int{r.KeepLast, r.KeepHourly, r.KeepDaily, r.KeepWeekly, r.KeepMonthly, r.KeepYearly, r.MinKeep} {
			if n < 0 {
				v.add("%s: retention counts must be >= 0", p)
				break
			}
		}
		if pol.Incremental.FullEvery < 0 {
			v.add("%s: incremental.fullEvery must be positive", p)
		}
		if pol.Concurrency < 1 || pol.Concurrency > 256 {
			v.add("%s: concurrency must be between 1 and 256", p)
		}
		if !oneOf(pol.Drill.Target, "local", "provider") {
			v.add("%s: drill.target must be local or provider", p)
		}
		if pol.Drill.Target == "provider" {
			if pol.Drill.TargetSource == "" || pol.Drill.TargetOwner == "" {
				v.add("%s: drill.targetSource and targetOwner required for provider drills", p)
			} else if _, ok := c.Source(pol.Drill.TargetSource); !ok {
				v.add("%s: drill.targetSource references unknown source %q", p, pol.Drill.TargetSource)
			}
		}
	}

	s := c.Server
	if !oneOf(s.Store.Driver, "sqlite", "postgres") {
		v.add("server.store.driver must be sqlite or postgres")
	}
	if s.Store.Driver == "postgres" && s.Store.DSN == "" {
		v.add("server.store.dsn required for postgres")
	}
	v.secret("server.store.dsn", s.Store.DSN)
	if !oneOf(s.ConfigMode, "file", "database") {
		v.add("server.configMode must be file or database")
	}
	v.secret("server.auth.sessionSecret", s.Auth.SessionSecret)
	v.secret("server.auth.local.bootstrapAdminPassword", s.Auth.Local.BootstrapAdminPassword)
	if o := s.Auth.OIDC; o != nil {
		if o.Issuer == "" || o.ClientID == "" {
			v.add("server.auth.oidc: issuer and clientId required")
		}
		v.secret("server.auth.oidc.clientSecret", o.ClientSecret)
		if o.DefaultRole != "" && !oneOf(o.DefaultRole, "viewer", "operator", "admin") {
			v.add("server.auth.oidc.defaultRole must be viewer, operator or admin")
		}
	}
	if !oneOf(c.Telemetry.Log.Level, "debug", "info", "warn", "error") {
		v.add("telemetry.log.level must be debug, info, warn or error")
	}
	if !oneOf(c.Telemetry.Log.Format, "text", "json") {
		v.add("telemetry.log.format must be text or json")
	}

	if len(v.problems) > 0 {
		return &ValidationError{Problems: v.problems}
	}
	return nil
}

// Events are the notification event names.
var Events = []string{"success", "failure", "partial", "warning", "drill-success", "drill-failure", "verify-failure", "restore-success", "restore-failure", "source-alert"}

func validateAzureAuth(v *validator, p string, a AzureAuth, methods ...string) {
	if !oneOf(a.Method, methods...) {
		v.add("%s.method must be one of %s", p, strings.Join(methods, ", "))
	}
	switch a.Method {
	case "pat":
		if a.Token == "" {
			v.add("%s.token required for method pat", p)
		}
	case "service-principal":
		if a.TenantID == "" || a.ClientID == "" || a.ClientSecret == "" {
			v.add("%s: tenantId, clientId and clientSecret required for service-principal", p)
		}
	case "certificate":
		if a.TenantID == "" || a.ClientID == "" || a.Certificate == "" {
			v.add("%s: tenantId, clientId and certificate required for certificate auth", p)
		}
	case "shared-key":
		if a.AccountKey == "" {
			v.add("%s.accountKey required for shared-key", p)
		}
	case "sas":
		if a.SASToken == "" {
			v.add("%s.sasToken required for sas", p)
		}
	case "connection-string":
		if a.ConnectionString == "" {
			v.add("%s.connectionString required", p)
		}
	}
	for name, r := range map[string]SecretRef{"token": a.Token, "clientSecret": a.ClientSecret, "certificate": a.Certificate, "certificatePassword": a.CertificatePassword, "accountKey": a.AccountKey, "sasToken": a.SASToken, "connectionString": a.ConnectionString} {
		v.secret(p+"."+name, r)
	}
}

func validateStorage(v *validator, p string, s Storage) {
	switch s.Type {
	case "filesystem":
		if s.Filesystem == nil || s.Filesystem.Path == "" {
			v.add("%s.filesystem.path required", p)
		}
	case "s3":
		if s.S3 == nil || s.S3.Bucket == "" {
			v.add("%s.s3.bucket required", p)
			return
		}
		v.secret(p+".s3.accessKeyId", s.S3.AccessKeyID)
		v.secret(p+".s3.secretAccessKey", s.S3.SecretAccessKey)
		v.secret(p+".s3.sessionToken", s.S3.SessionToken)
		if (s.S3.AccessKeyID == "") != (s.S3.SecretAccessKey == "") {
			v.add("%s.s3: accessKeyId and secretAccessKey must be set together", p)
		}
	case "azure":
		if s.Azure == nil || s.Azure.Container == "" || (s.Azure.AccountName == "" && s.Azure.Auth.ConnectionString == "") {
			v.add("%s.azure: accountName and container required", p)
			return
		}
		validateAzureAuth(v, p+".azure.auth", s.Azure.Auth, "shared-key", "sas", "connection-string", "service-principal", "certificate", "managed-identity", "workload-identity", "azure-cli", "default")
	case "gcs":
		if s.GCS == nil || s.GCS.Bucket == "" {
			v.add("%s.gcs.bucket required", p)
			return
		}
		v.secret(p+".gcs.credentials", s.GCS.Credentials)
	case "sftp":
		if s.SFTP == nil || s.SFTP.Host == "" || s.SFTP.Username == "" || s.SFTP.Path == "" {
			v.add("%s.sftp: host, username and path required", p)
			return
		}
		if s.SFTP.Password == "" && s.SFTP.PrivateKey == "" {
			v.add("%s.sftp: password or privateKey required", p)
		}
		if s.SFTP.KnownHosts == "" && !s.SFTP.InsecureIgnoreHostKey {
			v.add("%s.sftp: knownHosts required (or insecureIgnoreHostKey: true for testing)", p)
		}
		v.secret(p+".sftp.password", s.SFTP.Password)
		v.secret(p+".sftp.privateKey", s.SFTP.PrivateKey)
		v.secret(p+".sftp.privateKeyPassphrase", s.SFTP.PrivateKeyPassphrase)
	case "webdav":
		if s.WebDAV == nil || s.WebDAV.URL == "" {
			v.add("%s.webdav.url required", p)
			return
		}
		v.secret(p+".webdav.password", s.WebDAV.Password)
	case "rclone":
		if s.Rclone == nil || s.Rclone.Remote == "" {
			v.add("%s.rclone.remote required", p)
		}
	case "":
		v.add("%s.type required", p)
	default:
		v.add("%s: unknown storage type %q", p, s.Type)
	}
	if strings.HasPrefix(s.Prefix, "/") || strings.Contains(s.Prefix, "..") {
		v.add("%s.prefix must be relative and must not contain '..'", p)
	}
}

// ErrNoPolicies is returned when an operation needs a policy and none exist.
var ErrNoPolicies = errors.New("no policies configured")

var durationType = reflect.TypeFor[Duration]()

// negativeDurations reports every negative Duration anywhere in the
// configuration (e.g. "keepWithin: -30d"): none has a meaning, and code
// treats them as unset, which would silently weaken retention.
func negativeDurations(v *validator, rv reflect.Value, path string) {
	switch rv.Kind() {
	case reflect.Pointer, reflect.Interface:
		if !rv.IsNil() {
			negativeDurations(v, rv.Elem(), path)
		}
	case reflect.Struct:
		t := rv.Type()
		for i := range t.NumField() {
			f := t.Field(i)
			if !f.IsExported() {
				continue
			}
			name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			if name == "" || name == "-" {
				name = f.Name
			}
			p := name
			if path != "" {
				p = path + "." + name
			}
			negativeDurations(v, rv.Field(i), p)
		}
	case reflect.Slice, reflect.Array:
		for i := range rv.Len() {
			negativeDurations(v, rv.Index(i), fmt.Sprintf("%s[%d]", path, i))
		}
	case reflect.Map:
		iter := rv.MapRange()
		for iter.Next() {
			negativeDurations(v, iter.Value(), fmt.Sprintf("%s[%v]", path, iter.Key()))
		}
	case reflect.Int64:
		if rv.Type() == durationType && rv.Int() < 0 {
			v.add("%s: duration must not be negative (%s)", path, time.Duration(rv.Int()))
		}
	}
}
