package wizard

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"charm.land/huh/v2"

	"github.com/bogware/bilge-pump/internal/config"
	"github.com/bogware/bilge-pump/internal/model"
)

// InitOptions configure the init wizard.
type InitOptions struct {
	OutputPath string
	Format     config.Encoding
	Force      bool
	In         io.Reader
	Out        io.Writer
	Accessible bool
	// DeviceLogin runs the GitHub OAuth device flow (optional).
	DeviceLogin func(ctx context.Context, apiBaseURL, clientID string, scopes []string, prompt func(verificationURI, userCode string)) (string, error)
	// StoreSecret saves a value in the OS keychain (optional).
	StoreSecret func(service, account, value string) error
	// Check runs connectivity checks against the written config (optional).
	Check func(ctx context.Context, cfgPath string) error
	// FirstBackup runs the first backup (optional).
	FirstBackup func(ctx context.Context, cfgPath string, dryRun bool) error
}

type initWizard struct {
	*ui
	opts InitOptions
}

// RunInit runs the interactive configuration wizard and returns the path of
// the written configuration file.
func RunInit(ctx context.Context, opts InitOptions) (string, error) {
	if opts.Format == "" {
		opts.Format = config.YAML
	}
	if opts.OutputPath == "" {
		opts.OutputPath = "bilge-pump." + string(opts.Format)
	}
	w := &initWizard{ui: newUI(ctx, opts.In, opts.Out, opts.Accessible), opts: opts}
	return w.run()
}

func (w *initWizard) run() (string, error) {
	w.note("Welcome to bilge-pump", "This wizard builds a configuration for backing up your VCS platforms.\n"+
		"Nothing is backed up until you confirm, and no secret values are written to the\n"+
		"configuration file: you choose where each secret lives (environment variable,\n"+
		"file, OS keychain or a secret manager). Press Ctrl+C at any time to abort.")

	var a InitAnswers
	var providers []string
	if err := w.ui.run(huh.NewGroup(
		huh.NewMultiSelect[string]().
			Title("Which platforms do you want to back up?").
			Description("GitLab and Bitbucket support is coming soon.").
			Options(
				huh.NewOption("GitHub (github.com, Enterprise Cloud, Enterprise Server)", "github").Selected(true),
				huh.NewOption("Azure DevOps (Services or Server)", "azuredevops"),
				huh.NewOption("Plain git remotes (any git server over HTTPS/SSH, git data only)", "plaingit"),
			).
			Value(&providers).
			Validate(func(v []string) error {
				if len(v) == 0 {
					return errors.New("choose at least one platform")
				}
				return nil
			}),
	)); err != nil {
		return "", err
	}
	used := map[string]bool{}
	for _, p := range providers {
		var s SourceAnswers
		var err error
		switch p {
		case "github":
			s, err = w.github(used)
		case "azuredevops":
			s, err = w.azureDevOps(used)
		case "plaingit":
			s, err = w.plainGit(used)
		}
		if err != nil {
			return "", err
		}
		used[s.Name] = true
		a.Sources = append(a.Sources, s)
	}

	arts, err := w.artifacts()
	if err != nil {
		return "", err
	}
	a.Artifacts = arts

	dused := map[string]bool{}
	for {
		d, err := w.destination(dused, len(a.Destinations) == 0)
		if err != nil {
			return "", err
		}
		dused[d.Name] = true
		a.Destinations = append(a.Destinations, d)
		more, err := w.confirm("Add another destination?", "A second copy in a different location or account follows the 3-2-1 rule.", false)
		if err != nil {
			return "", err
		}
		if !more {
			break
		}
	}

	if err := w.policy(&a); err != nil {
		return "", err
	}
	if err := w.notifications(&a); err != nil {
		return "", err
	}

	cfg, err := BuildConfig(a)
	if err != nil {
		return "", fmt.Errorf("the answers do not form a valid configuration: %w", err)
	}
	return w.review(cfg)
}

// secret asks where a secret lives and optionally stores it in the OS keychain.
func (w *initWizard) secret(title, defaultKind, defaultValue string, optional bool) (SecretAnswer, error) {
	ans := SecretAnswer{Kind: defaultKind, Value: defaultValue}
	opts := []huh.Option[string]{}
	if optional {
		opts = append(opts, huh.NewOption("None", ""))
	}
	for _, k := range SecretKinds {
		opts = append(opts, huh.NewOption(k.Label, k.Kind))
	}
	if err := w.ui.run(huh.NewGroup(
		huh.NewSelect[string]().Title(title).Description("Where is this secret stored? Only the reference is written to the config.").Options(opts...).Value(&ans.Kind),
	)); err != nil {
		return ans, err
	}
	if ans.Kind == "" {
		return SecretAnswer{}, nil
	}
	placeholder := map[string]string{
		"env": "GITHUB_TOKEN", "file": "/run/secrets/token", "keyring": "bilge-pump/github",
		"vault": "secret/bilge-pump#token", "aws-sm": "bilge-pump/github#token", "aws-ssm": "/bilge-pump/github-token",
		"azure-kv": "my-vault/github-token", "gcp-sm": "projects/my-project/secrets/github-token",
	}[ans.Kind]
	if ans.Kind != defaultKind {
		// The suggested default belongs to another location type.
		ans.Value = ""
	}
	if err := w.ui.run(huh.NewGroup(
		huh.NewInput().Title("Reference (" + ans.Kind + ":...)").Placeholder(placeholder).Value(&ans.Value).Validate(required("a reference")),
	)); err != nil {
		return ans, err
	}
	if ans.Kind == "keyring" && w.opts.StoreSecret != nil {
		store, err := w.confirm("Store the secret in the OS keychain now?", "You will be asked for the value; it is saved by the operating system, not in the config.", true)
		if err != nil {
			return ans, err
		}
		if store {
			svc, acct, ok := strings.Cut(ans.Value, "/")
			if !ok || svc == "" || acct == "" {
				return ans, errors.New("keychain references must look like service/account")
			}
			var value string
			if err := w.ui.run(huh.NewGroup(huh.NewInput().Title("Secret value").EchoMode(huh.EchoModePassword).Value(&value).Validate(required("the value")))); err != nil {
				return ans, err
			}
			if err := w.opts.StoreSecret(svc, acct, value); err != nil {
				return ans, fmt.Errorf("storing secret in OS keychain: %w", err)
			}
			w.note("Stored in the OS keychain", "Referenced as keyring:"+ans.Value)
		}
	}
	return ans, nil
}

func uniqueName(base string, used map[string]bool) string {
	if !used[base] {
		return base
	}
	for i := 2; ; i++ {
		n := fmt.Sprintf("%s-%d", base, i)
		if !used[n] {
			return n
		}
	}
}

func notUsed(used map[string]bool) func(string) error {
	return func(s string) error {
		if err := validName(s); err != nil {
			return err
		}
		if used[strings.TrimSpace(s)] {
			return errors.New("name already used")
		}
		return nil
	}
}

func (w *initWizard) github(used map[string]bool) (SourceAnswers, error) {
	s := SourceAnswers{Type: "github", Name: uniqueName("github", used), GitHubInstance: "github.com", GitHubAuth: "app", IncludeForks: true, IncludeArchived: true}
	if err := w.ui.run(
		huh.NewGroup(
			huh.NewNote().Title("GitHub source"),
			huh.NewInput().Title("Source name").Value(&s.Name).Validate(notUsed(used)),
			huh.NewSelect[string]().Title("GitHub instance").Options(
				huh.NewOption("github.com (Free, Team, Enterprise Cloud incl. managed users)", "github.com"),
				huh.NewOption("GitHub Enterprise Cloud with data residency (*.ghe.com)", "ghe.com"),
				huh.NewOption("GitHub Enterprise Server (self-hosted)", "server"),
			).Value(&s.GitHubInstance),
		),
		huh.NewGroup(
			huh.NewInput().TitleFunc(func() string {
				if s.GitHubInstance == "ghe.com" {
					return "ghe.com subdomain (e.g. contoso for contoso.ghe.com)"
				}
				return "GitHub Enterprise Server URL (e.g. https://ghe.example.com)"
			}, &s.GitHubInstance).Value(&s.GitHubHost).Validate(required("a host")),
		).WithHideFunc(func() bool { return s.GitHubInstance == "github.com" }),
		huh.NewGroup(
			huh.NewSelect[string]().Title("Authentication").Options(
				huh.NewOption("GitHub App (recommended for organizations: higher rate limits, no user seat, fine-grained)", "app"),
				huh.NewOption("Personal access token (fine-grained or classic)", "token"),
				huh.NewOption("Log in with your browser (OAuth device flow; token kept in the OS keychain)", "device"),
			).Value(&s.GitHubAuth),
		),
	); err != nil {
		return s, err
	}
	var err error
	switch s.GitHubAuth {
	case "app":
		var appID, instID string
		if err := w.ui.run(huh.NewGroup(
			huh.NewInput().Title("App ID").Value(&appID).Validate(requiredInt),
			huh.NewInput().Title("Installation ID (leave empty to discover per organization)").Value(&instID).Validate(optionalInt),
		)); err != nil {
			return s, err
		}
		s.AppID, s.InstallationID = atoi64(appID), atoi64(instID)
		if s.Secret, err = w.secret("GitHub App private key (PEM)", "file", "/run/secrets/github-app.pem", false); err != nil {
			return s, err
		}
	case "token":
		if s.Secret, err = w.secret("GitHub token", "env", "GITHUB_TOKEN", false); err != nil {
			return s, err
		}
	case "device":
		if err := w.ui.run(huh.NewGroup(
			huh.NewInput().Title("OAuth App client ID").Description("Create an OAuth app with device flow enabled in your organization settings.").Value(&s.ClientID).Validate(required("a client ID")),
		)); err != nil {
			return s, err
		}
		s.Secret = SecretAnswer{Kind: "keyring", Value: "bilge-pump/github-" + s.Name}
		if w.opts.DeviceLogin != nil && w.opts.StoreSecret != nil {
			login, err := w.confirm("Log in now?", "Opens the GitHub device flow; the token is stored in the OS keychain.", true)
			if err != nil {
				return s, err
			}
			if login {
				api, aerr := githubAPIURL(s)
				if aerr != nil {
					return s, aerr
				}
				if api == "" {
					api = "https://api.github.com"
				}
				token, lerr := w.opts.DeviceLogin(w.ctx, api, s.ClientID, []string{"repo", "read:org", "admin:org", "workflow", "gist", "read:project"}, func(uri, code string) {
					w.note("Authorize bilge-pump", fmt.Sprintf("Open %s and enter the code %s", uri, code))
				})
				if lerr != nil {
					return s, fmt.Errorf("device login: %w", lerr)
				}
				if err := w.opts.StoreSecret("bilge-pump", "github-"+s.Name, token); err != nil {
					return s, fmt.Errorf("storing token: %w", err)
				}
				w.note("Logged in", "Token stored in the OS keychain as keyring:"+s.Secret.Value)
			}
		}
	}
	var orgs, ents, users, repos, include, exclude string
	if err := w.ui.run(
		huh.NewGroup(
			huh.NewNote().Title("What to back up").Description("Separate entries with commas. At least one scope is required."),
			huh.NewInput().Title("Organizations").Placeholder("example-org, another-org").Value(&orgs),
			huh.NewInput().Title("Enterprises (all their organizations)").Placeholder("contoso").Value(&ents),
			huh.NewInput().Title("Users (their personal repositories)").Placeholder("octo-user").Value(&users),
			huh.NewInput().Title("Individual repositories (owner/name)").Placeholder("example-org/widgets").Value(&repos),
			huh.NewConfirm().Title("Include repositories of the authenticated user?").Value(&s.AuthenticatedUser),
			huh.NewConfirm().Title("Back up gists?").Value(&s.Gists),
		),
		huh.NewGroup(
			huh.NewInput().Title("Include patterns (glob on owner/name; empty = everything)").Placeholder("example-org/*").Value(&include),
			huh.NewInput().Title("Exclude patterns").Placeholder("example-org/sandbox-*").Value(&exclude),
			huh.NewConfirm().Title("Include forks?").Value(&s.IncludeForks),
			huh.NewConfirm().Title("Include archived repositories?").Value(&s.IncludeArchived),
		),
	); err != nil {
		return s, err
	}
	s.Organizations, s.Enterprises, s.Users, s.Repositories = trimList([]string{orgs}), trimList([]string{ents}), trimList([]string{users}), trimList([]string{repos})
	s.Include, s.Exclude = trimList([]string{include}), trimList([]string{exclude})
	if len(s.Organizations)+len(s.Enterprises)+len(s.Users)+len(s.Repositories) == 0 && !s.AuthenticatedUser {
		return s, errors.New("a GitHub source needs at least one organization, enterprise, user, repository or the authenticated user")
	}
	return s, nil
}

func (w *initWizard) azureDevOps(used map[string]bool) (SourceAnswers, error) {
	s := SourceAnswers{Type: "azuredevops", Name: uniqueName("azure-devops", used), ADOInstance: "services", ADOAuth: "pat", IncludeForks: true, IncludeArchived: true}
	var orgs, projects, include, exclude string
	if err := w.ui.run(
		huh.NewGroup(
			huh.NewNote().Title("Azure DevOps source"),
			huh.NewInput().Title("Source name").Value(&s.Name).Validate(notUsed(used)),
			huh.NewSelect[string]().Title("Instance").Options(
				huh.NewOption("Azure DevOps Services (dev.azure.com)", "services"),
				huh.NewOption("Azure DevOps Server (self-hosted)", "server"),
			).Value(&s.ADOInstance),
		),
		huh.NewGroup(
			huh.NewInput().Title("Server URL (e.g. https://ado.example.com/tfs)").Value(&s.ADOURL).Validate(required("a URL")),
		).WithHideFunc(func() bool { return s.ADOInstance != "server" }),
		huh.NewGroup(
			huh.NewSelect[string]().Title("Authentication").Options(
				huh.NewOption("Personal access token", "pat"),
				huh.NewOption("Entra ID service principal (client secret)", "service-principal"),
				huh.NewOption("Managed identity (Azure-hosted runners)", "managed-identity"),
				huh.NewOption("Workload identity federation (Kubernetes, GitHub Actions, ECS)", "workload-identity"),
				huh.NewOption("Azure CLI login (interactive use)", "azure-cli"),
				huh.NewOption("Default Azure credential chain", "default"),
			).Value(&s.ADOAuth),
		),
		huh.NewGroup(
			huh.NewInput().Title("Tenant ID").Value(&s.TenantID),
			huh.NewInput().Title("Client ID").Value(&s.ADOClientID),
		).WithHideFunc(func() bool {
			return s.ADOAuth != "service-principal" && s.ADOAuth != "managed-identity" && s.ADOAuth != "workload-identity"
		}),
	); err != nil {
		return s, err
	}
	var err error
	switch s.ADOAuth {
	case "pat":
		if s.ADOSecret, err = w.secret("Azure DevOps personal access token", "env", "AZURE_DEVOPS_PAT", false); err != nil {
			return s, err
		}
	case "service-principal":
		if s.ADOSecret, err = w.secret("Service principal client secret", "env", "AZURE_CLIENT_SECRET", false); err != nil {
			return s, err
		}
	}
	if err := w.ui.run(huh.NewGroup(
		huh.NewNote().Title("What to back up").Description("Separate entries with commas."),
		huh.NewInput().Title("Organizations (or collections on Server) — all their projects").Placeholder("contoso").Value(&orgs),
		huh.NewInput().Title("Individual projects (organization/project)").Placeholder("contoso/Fabrikam").Value(&projects),
		huh.NewInput().Title("Include patterns (glob on organization/project/repo)").Value(&include),
		huh.NewInput().Title("Exclude patterns").Value(&exclude),
		huh.NewConfirm().Title("Include forks?").Value(&s.IncludeForks),
	)); err != nil {
		return s, err
	}
	s.ADOOrgs, s.ADOProjects = trimList([]string{orgs}), trimList([]string{projects})
	s.Include, s.Exclude = trimList([]string{include}), trimList([]string{exclude})
	if len(s.ADOOrgs)+len(s.ADOProjects) == 0 {
		return s, errors.New("an Azure DevOps source needs at least one organization or project")
	}
	return s, nil
}

func (w *initWizard) plainGit(used map[string]bool) (SourceAnswers, error) {
	s := SourceAnswers{Type: "plaingit", Name: uniqueName("git", used), IncludeForks: true, IncludeArchived: true}
	var urls string
	if err := w.ui.run(huh.NewGroup(
		huh.NewNote().Title("Plain git remotes").Description("Backs up git data (all refs, LFS) from any server."),
		huh.NewInput().Title("Source name").Value(&s.Name).Validate(notUsed(used)),
		huh.NewText().Title("Repository URLs (one per line)").Placeholder("https://git.example.com/team/app.git\nssh://git@git.example.com/team/lib.git").Value(&urls).Validate(required("at least one URL")),
		huh.NewInput().Title("Username for HTTPS (optional)").Value(&s.PlainUsername),
	)); err != nil {
		return s, err
	}
	s.PlainURLs = splitLines(urls)
	var err error
	if s.PlainSecret, err = w.secret("HTTPS password / token (optional)", "", "", true); err != nil {
		return s, err
	}
	if s.PlainSSHKey, err = w.secret("SSH private key (optional)", "", "", true); err != nil {
		return s, err
	}
	return s, nil
}

func (w *initWizard) artifacts() ([]string, error) {
	labels := map[model.ArtifactKind]string{
		model.ArtifactGit: "git — all branches, tags and refs", model.ArtifactPullRefs: "pull-refs — refs/pull/* heads",
		model.ArtifactLFS: "lfs — Git LFS objects", model.ArtifactWiki: "wiki — repository and project wikis",
		model.ArtifactIssues: "issues — with comments, events, reactions", model.ArtifactPullRequests: "pull-requests — reviews and threads",
		model.ArtifactWorkItems: "work-items — Azure Boards items, history, attachments", model.ArtifactSecrets: "secrets — names only; restored as placeholders",
		model.ArtifactPackages: "packages — GitHub Packages / Azure Artifacts (large; opt-in)",
	}
	def := model.DefaultArtifacts()
	var selected []string
	var opts []huh.Option[string]
	for _, k := range model.AllArtifacts {
		label := labels[k]
		if label == "" {
			label = string(k)
		}
		o := huh.NewOption(label, string(k))
		if def[k] {
			o = o.Selected(true)
			selected = append(selected, string(k))
		}
		opts = append(opts, o)
	}
	err := w.ui.run(huh.NewGroup(
		huh.NewMultiSelect[string]().
			Title("What should be backed up?").
			Description("Everything except packages is selected. Kinds a platform does not support are skipped automatically.").
			Options(opts...).
			Height(16).
			Value(&selected).
			Validate(func(v []string) error {
				if len(v) == 0 {
					return errors.New("select at least one artifact kind")
				}
				return nil
			}),
	))
	return selected, err
}

func (w *initWizard) destination(used map[string]bool, first bool) (DestinationAnswers, error) {
	d := DestinationAnswers{Name: uniqueName("primary", used), StorageType: "s3", Format: "kopia", Encryption: "passphrase", Compression: "zstd", Immutability: "none", AzureAuth: "default", SFTPPort: 22}
	if !first {
		d.Name = uniqueName("secondary", used)
	}
	var port string
	if err := w.ui.run(
		huh.NewGroup(
			huh.NewNote().Title("Backup destination"),
			huh.NewInput().Title("Destination name").Value(&d.Name).Validate(notUsed(used)),
			huh.NewSelect[string]().Title("Format").Options(
				huh.NewOption("kopia — deduplicated, encrypted, incremental snapshots (recommended)", "kopia"),
				huh.NewOption("bundle — portable git bundles; restorable with plain `git clone`", "bundle"),
				huh.NewOption("archive — one self-contained tar.zst per snapshot (cold storage, tape, legal export)", "archive"),
				huh.NewOption("mirror — browsable bare repositories plus snapshot history", "mirror"),
				huh.NewOption("git-remote — push mirrors to another git server (hot standby)", "git-remote"),
			).Value(&d.Format),
		),
		huh.NewGroup(
			huh.NewSelect[string]().Title("Storage").Options(
				huh.NewOption("Amazon S3 or S3-compatible (MinIO, Wasabi, R2, B2, Ceph)", "s3"),
				huh.NewOption("Azure Blob Storage", "azure"),
				huh.NewOption("Google Cloud Storage", "gcs"),
				huh.NewOption("Local disk / NAS / SMB share", "filesystem"),
				huh.NewOption("SFTP server", "sftp"),
				huh.NewOption("WebDAV server", "webdav"),
				huh.NewOption("rclone remote (70+ services)", "rclone"),
			).Value(&d.StorageType),
		).WithHideFunc(func() bool { return d.Format == "git-remote" }),
	); err != nil {
		return d, err
	}
	var err error
	if d.Format == "git-remote" {
		if err := w.ui.run(huh.NewGroup(
			huh.NewInput().Title("Target URL template").Description("Placeholders: {host} {owner} {name} {owner_path}").Placeholder("https://git.example.com/mirror/{owner_path}/{name}.git").Value(&d.GitRemoteURLTemplate).Validate(required("a URL template")),
			huh.NewInput().Title("Username (optional)").Value(&d.GitRemoteUsername),
		)); err != nil {
			return d, err
		}
		d.GitRemotePassword, err = w.secret("Target password / token (optional)", "", "", true)
		return d, err
	}
	switch d.StorageType {
	case "filesystem":
		err = w.ui.run(huh.NewGroup(huh.NewInput().Title("Directory path").Placeholder("/mnt/backups/bilge-pump or \\\\nas\\backups\\bilge-pump").Value(&d.Path).Validate(required("a path"))))
	case "s3":
		var ownKeys bool
		err = w.ui.run(huh.NewGroup(
			huh.NewInput().Title("Bucket").Value(&d.Bucket).Validate(required("a bucket")),
			huh.NewInput().Title("Region").Placeholder("us-east-1").Value(&d.Region),
			huh.NewInput().Title("Endpoint (S3-compatible services only)").Placeholder("https://s3.example.com").Value(&d.Endpoint),
			huh.NewConfirm().Title("Use path-style addressing? (most S3-compatible services)").Value(&d.UsePathStyle),
			huh.NewInput().Title("Key prefix (folder)").Placeholder("bilge-pump").Value(&d.Prefix),
			huh.NewConfirm().Title("Use explicit access keys?").Description("No = default AWS credential chain (env, profile, ECS task role, instance role).").Value(&ownKeys),
		))
		if err == nil && ownKeys {
			if d.S3AccessKey, err = w.secret("Access key ID", "env", "AWS_ACCESS_KEY_ID", false); err == nil {
				d.S3SecretKey, err = w.secret("Secret access key", "env", "AWS_SECRET_ACCESS_KEY", false)
			}
		}
	case "azure":
		err = w.ui.run(huh.NewGroup(
			huh.NewInput().Title("Storage account name").Value(&d.AccountName).Validate(required("an account")),
			huh.NewInput().Title("Container").Value(&d.Container).Validate(required("a container")),
			huh.NewInput().Title("Key prefix (folder)").Value(&d.Prefix),
			huh.NewSelect[string]().Title("Authentication").Options(
				huh.NewOption("Default Azure credential chain (managed identity, workload identity, CLI)", "default"),
				huh.NewOption("Managed identity", "managed-identity"),
				huh.NewOption("Account key", "shared-key"),
				huh.NewOption("SAS token", "sas"),
			).Value(&d.AzureAuth),
		))
		if err == nil && (d.AzureAuth == "shared-key" || d.AzureAuth == "sas") {
			d.AzureSecret, err = w.secret("Account key / SAS token", "env", "AZURE_STORAGE_KEY", false)
		}
	case "gcs":
		err = w.ui.run(huh.NewGroup(
			huh.NewInput().Title("Bucket").Value(&d.Bucket).Validate(required("a bucket")),
			huh.NewInput().Title("Key prefix (folder)").Value(&d.Prefix),
		))
		if err == nil {
			d.GCSCredentials, err = w.secret("Service account JSON (None = application default credentials)", "", "", true)
		}
	case "sftp":
		port = "22"
		err = w.ui.run(huh.NewGroup(
			huh.NewInput().Title("Host").Value(&d.SFTPHost).Validate(required("a host")),
			huh.NewInput().Title("Port").Value(&port).Validate(requiredInt),
			huh.NewInput().Title("Username").Value(&d.SFTPUser).Validate(required("a username")),
			huh.NewInput().Title("Remote path").Value(&d.SFTPPath).Validate(required("a path")),
			huh.NewInput().Title("known_hosts file").Placeholder("~/.ssh/known_hosts").Value(&d.SFTPKnownHosts).Validate(required("a known_hosts file")),
		))
		d.SFTPPort = int(atoi64(port))
		if err == nil {
			d.SFTPKey, err = w.secret("SSH private key", "file", "/run/secrets/sftp_key", false)
		}
	case "webdav":
		err = w.ui.run(huh.NewGroup(
			huh.NewInput().Title("WebDAV URL").Value(&d.WebDAVURL).Validate(required("a URL")),
			huh.NewInput().Title("Username").Value(&d.WebDAVUser),
		))
		if err == nil {
			d.WebDAVPassword, err = w.secret("Password", "env", "WEBDAV_PASSWORD", true)
		}
	case "rclone":
		err = w.ui.run(huh.NewGroup(huh.NewInput().Title("rclone remote path").Placeholder("mydrive:backups/bilge-pump").Value(&d.RcloneRemote).Validate(required("a remote"))))
	}
	if err != nil {
		return d, err
	}
	if err := w.encryption(&d); err != nil {
		return d, err
	}
	if err := w.ui.run(huh.NewGroup(
		huh.NewSelect[string]().Title("Compression").Options(
			huh.NewOption("zstd (recommended)", "zstd"), huh.NewOption("s2 (fastest)", "s2"),
			huh.NewOption("gzip (most compatible)", "gzip"), huh.NewOption("none", "none"),
		).Value(&d.Compression),
	)); err != nil {
		return d, err
	}
	if d.StorageType == "s3" || d.StorageType == "azure" || d.StorageType == "gcs" || d.StorageType == "filesystem" {
		if err := w.immutability(&d); err != nil {
			return d, err
		}
	}
	return d, nil
}

func (w *initWizard) encryption(d *DestinationAnswers) error {
	for {
		if err := w.ui.run(huh.NewGroup(
			huh.NewSelect[string]().Title("Encryption").Description("Backups are encrypted on this machine before upload (age). Choose what protects the key.").Options(
				huh.NewOption("Passphrase", "passphrase"),
				huh.NewOption("AWS KMS", "aws-kms"),
				huh.NewOption("Azure Key Vault", "azure-keyvault"),
				huh.NewOption("Google Cloud KMS", "gcp-kms"),
				huh.NewOption("HashiCorp Vault Transit", "vault-transit"),
				huh.NewOption("age public keys (offline / hardware keys)", "age"),
				huh.NewOption("None (not recommended)", "none"),
			).Value(&d.Encryption),
		)); err != nil {
			return err
		}
		if d.Encryption != "none" {
			break
		}
		ok, err := w.confirm("Store backups UNENCRYPTED?", "Anyone with access to the storage will be able to read all of your source code, issues and settings. This is recorded in every snapshot.", false)
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
	}
	var err error
	switch d.Encryption {
	case "passphrase":
		d.Passphrase, err = w.secret("Encryption passphrase (12+ characters; losing it means losing the backups)", "env", "BILGE_PUMP_PASSPHRASE", false)
	case "aws-kms", "gcp-kms", "azure-keyvault":
		title := map[string]string{"aws-kms": "KMS key ARN or alias", "gcp-kms": "Key resource name (projects/.../cryptoKeys/...)", "azure-keyvault": "Key URL (https://VAULT.vault.azure.net/keys/NAME)"}[d.Encryption]
		fields := []huh.Field{huh.NewInput().Title(title).Value(&d.KeyID).Validate(required("a key"))}
		if d.Encryption == "aws-kms" {
			fields = append(fields, huh.NewInput().Title("Region (optional)").Value(&d.KMSRegion))
		}
		err = w.ui.run(huh.NewGroup(fields...))
	case "vault-transit":
		err = w.ui.run(huh.NewGroup(
			huh.NewInput().Title("Vault address").Placeholder("https://vault.example.com:8200").Value(&d.VaultAddress).Validate(required("an address")),
			huh.NewInput().Title("Transit key name").Value(&d.KeyID).Validate(required("a key name")),
		))
		if err == nil {
			d.VaultToken, err = w.secret("Vault token (None = VAULT_TOKEN / agent)", "env", "VAULT_TOKEN", true)
		}
	case "age":
		var recips string
		err = w.ui.run(huh.NewGroup(huh.NewText().Title("age recipients (age1..., one per line)").Value(&recips).Validate(func(s string) error {
			list := splitLines(s)
			if len(list) == 0 {
				return errors.New("at least one recipient is required")
			}
			for _, r := range list {
				if !strings.HasPrefix(r, "age1") {
					return fmt.Errorf("%q is not an age public key", r)
				}
			}
			return nil
		})))
		d.AgeRecipients = splitLines(recips)
	}
	if err != nil {
		return err
	}
	var escrow string
	if err := w.ui.run(huh.NewGroup(
		huh.NewText().Title("Break-glass age recipients (optional, one per line)").Description("Extra public keys that can also unlock the keyring, e.g. an offline key kept in a safe.").Value(&escrow).Validate(func(s string) error {
			for _, r := range splitLines(s) {
				if !strings.HasPrefix(r, "age1") {
					return fmt.Errorf("%q is not an age public key", r)
				}
			}
			return nil
		}),
	)); err != nil {
		return err
	}
	d.EscrowRecipients = splitLines(escrow)
	return nil
}

func (w *initWizard) immutability(d *DestinationAnswers) error {
	d.ImmutabilityPeriod = "30d"
	if err := w.ui.run(
		huh.NewGroup(
			huh.NewSelect[string]().Title("Immutability (ransomware protection)").Description("Locks each snapshot for a period so nobody can delete or alter it — not even with stolen credentials.").Options(
				huh.NewOption("None", "none"),
				huh.NewOption("Governance — privileged admins can still remove locks", "governance"),
				huh.NewOption("Compliance — nobody can shorten or remove locks until they expire", "compliance"),
			).Value(&d.Immutability),
		),
		huh.NewGroup(
			huh.NewInput().Title("Lock period").Placeholder("30d").Value(&d.ImmutabilityPeriod).Validate(func(s string) error {
				p, err := config.ParseDuration(s)
				if err != nil {
					return err
				}
				if p <= 0 {
					return errors.New("period must be positive")
				}
				return nil
			}),
		).WithHideFunc(func() bool { return d.Immutability == "none" }),
	); err != nil {
		return err
	}
	if d.Immutability == "compliance" {
		ok, err := w.confirm("Use compliance mode?", "Compliance locks cannot be shortened or removed by anyone, including the storage account owner or AWS root, until they expire. Storage costs are committed for the whole period.", false)
		if err != nil {
			return err
		}
		if !ok {
			d.Immutability = "governance"
		}
	}
	if d.Immutability != "none" && d.StorageType == "filesystem" {
		w.note("Note", "On a filesystem, immutability is best-effort (read-only files). Use S3 Object Lock, Azure immutable blobs or GCS retention for real WORM protection.")
	}
	return nil
}

func (w *initWizard) policy(a *InitAnswers) error {
	a.PolicyName, a.Retention, a.Schedule, a.Timezone = "nightly", "standard", "nightly", "UTC"
	a.Fsck, a.Drill, a.DrillSchedule = true, true, DefaultDrillSchedule
	var keepLast, daily, weekly, monthly, yearly = "0", "7", "4", "12", "3"
	sample := "5"
	if err := w.ui.run(
		huh.NewGroup(
			huh.NewNote().Title("Policy").Description("A policy ties sources to destinations with a schedule, retention and checks."),
			huh.NewInput().Title("Policy name").Value(&a.PolicyName).Validate(validName),
			huh.NewSelect[string]().Title("Retention").Options(
				huh.NewOption("Standard — 7 daily, 4 weekly, 12 monthly, 3 yearly", "standard"),
				huh.NewOption("Compliance — 30 daily, 52 weekly, 84 monthly, 7 yearly (7 years)", "compliance"),
				huh.NewOption("Minimal — keep the last 3", "minimal"),
				huh.NewOption("Custom", "custom"),
			).Value(&a.Retention),
		),
		huh.NewGroup(
			huh.NewInput().Title("Keep last").Value(&keepLast).Validate(optionalInt),
			huh.NewInput().Title("Keep daily").Value(&daily).Validate(optionalInt),
			huh.NewInput().Title("Keep weekly").Value(&weekly).Validate(optionalInt),
			huh.NewInput().Title("Keep monthly").Value(&monthly).Validate(optionalInt),
			huh.NewInput().Title("Keep yearly").Value(&yearly).Validate(optionalInt),
		).WithHideFunc(func() bool { return a.Retention != "custom" }),
		huh.NewGroup(
			huh.NewSelect[string]().Title("Schedule (used by `bilge-pump daemon` and `bilge-pump server`)").Options(
				huh.NewOption("Nightly at 02:00", "nightly"),
				huh.NewOption("Every 6 hours", "every-6h"),
				huh.NewOption("Hourly", "hourly"),
				huh.NewOption("Custom cron expression", "custom"),
				huh.NewOption("None (run `bilge-pump backup` from your own scheduler)", "none"),
			).Value(&a.Schedule),
		),
		huh.NewGroup(
			huh.NewInput().Title("Cron expression").Placeholder("30 1 * * *").Value(&a.CustomCron).Validate(validCron),
		).WithHideFunc(func() bool { return a.Schedule != "custom" }),
		huh.NewGroup(
			huh.NewInput().Title("Timezone (IANA name)").Placeholder("UTC, Europe/Berlin, America/New_York").Value(&a.Timezone).Validate(validTZ),
		).WithHideFunc(func() bool { return a.Schedule == "none" }),
		huh.NewGroup(
			huh.NewConfirm().Title("Run git fsck on every backup?").Description("Detects corruption before it is stored (recommended).").Value(&a.Fsck),
			huh.NewConfirm().Title("Run weekly restore drills?").Description("Restores a random sample and verifies it, proving backups are restorable (recommended).").Value(&a.Drill),
		),
		huh.NewGroup(
			huh.NewInput().Title("Units per drill").Value(&sample).Validate(requiredInt),
		).WithHideFunc(func() bool { return !a.Drill }),
	); err != nil {
		return err
	}
	if a.Retention == "custom" {
		a.CustomRetain = config.Retention{KeepLast: int(atoi64(keepLast)), KeepDaily: int(atoi64(daily)), KeepWeekly: int(atoi64(weekly)), KeepMonthly: int(atoi64(monthly)), KeepYearly: int(atoi64(yearly))}
	}
	a.DrillSample = int(atoi64(sample))
	return nil
}

func (w *initWizard) notifications(a *InitAnswers) error {
	used := map[string]bool{}
	for {
		typ := ""
		title := "Add a notification?"
		if len(a.Notifications) > 0 {
			title = "Add another notification?"
		}
		if err := w.ui.run(huh.NewGroup(huh.NewSelect[string]().Title(title).Description("Get told about failed backups, drills and verification.").Options(
			huh.NewOption("No (done)", ""),
			huh.NewOption("Slack", "slack"), huh.NewOption("Microsoft Teams", "teams"),
			huh.NewOption("Email (SMTP)", "email"), huh.NewOption("Amazon SNS topic", "sns"),
			huh.NewOption("Webhook (signed JSON)", "webhook"),
			huh.NewOption("PagerDuty", "pagerduty"),
		).Value(&typ))); err != nil {
			return err
		}
		if typ == "" {
			return nil
		}
		n := NotificationAnswers{Type: typ, Name: uniqueName(typ, used), SMTPPort: 587}
		on := []string{"failure", "partial", "drill-failure", "verify-failure", "source-alert"}
		var err error
		if err = w.ui.run(huh.NewGroup(
			huh.NewInput().Title("Name").Value(&n.Name).Validate(notUsed(used)),
			huh.NewMultiSelect[string]().Title("Events").Options(
				huh.NewOption("failure", "failure").Selected(true), huh.NewOption("partial", "partial").Selected(true),
				huh.NewOption("success", "success"), huh.NewOption("warning", "warning"),
				huh.NewOption("drill-failure", "drill-failure").Selected(true), huh.NewOption("drill-success", "drill-success"),
				huh.NewOption("verify-failure", "verify-failure").Selected(true),
				huh.NewOption("source-alert (rewritten history, missing repositories)", "source-alert").Selected(true),
				huh.NewOption("restore-success", "restore-success"), huh.NewOption("restore-failure", "restore-failure"),
			).Value(&on),
		)); err != nil {
			return err
		}
		n.On = on
		switch typ {
		case "slack":
			n.Secret, err = w.secret("Slack incoming webhook URL", "env", "SLACK_WEBHOOK_URL", false)
		case "teams":
			n.Secret, err = w.secret("Teams workflow / incoming webhook URL", "env", "TEAMS_WEBHOOK_URL", false)
		case "pagerduty":
			n.Secret, err = w.secret("PagerDuty Events v2 routing key", "env", "PAGERDUTY_ROUTING_KEY", false)
		case "sns":
			err = w.ui.run(huh.NewGroup(huh.NewInput().Title("SNS topic ARN").Description("bilge-pump publishes with its AWS credentials (needs sns:Publish).").Value(&n.TopicARN).Validate(required("a topic ARN"))))
		case "webhook":
			if err = w.ui.run(huh.NewGroup(huh.NewInput().Title("Webhook URL").Value(&n.URL).Validate(required("a URL")))); err == nil {
				n.Secret, err = w.secret("HMAC signing secret (optional)", "env", "BILGE_PUMP_WEBHOOK_SECRET", true)
			}
		case "email":
			var port, to string
			port = "587"
			if err = w.ui.run(huh.NewGroup(
				huh.NewInput().Title("SMTP host").Value(&n.SMTPHost).Validate(required("a host")),
				huh.NewInput().Title("SMTP port").Value(&port).Validate(requiredInt),
				huh.NewInput().Title("SMTP username (optional)").Value(&n.SMTPUsername),
				huh.NewInput().Title("From address").Value(&n.From).Validate(required("a from address")),
				huh.NewInput().Title("To addresses (comma separated)").Value(&to).Validate(required("at least one recipient")),
			)); err == nil {
				n.SMTPPort = int(atoi64(port))
				n.To = trimList([]string{to})
				if n.SMTPUsername != "" {
					n.Secret, err = w.secret("SMTP password", "env", "SMTP_PASSWORD", false)
				}
			}
		}
		if err != nil {
			return err
		}
		used[n.Name] = true
		a.Notifications = append(a.Notifications, n)
	}
}

func (w *initWizard) review(cfg *config.Config) (string, error) {
	path := w.opts.OutputPath
	format := string(w.opts.Format)
	if err := w.ui.run(huh.NewGroup(
		huh.NewSelect[string]().Title("File format").Options(huh.NewOption("YAML", "yaml"), huh.NewOption("TOML", "toml")).Value(&format),
		huh.NewInput().Title("Write configuration to").Value(&path).Validate(required("a path")),
	)); err != nil {
		return "", err
	}
	enc := config.Encoding(format)
	if ext := strings.ToLower(filepath.Ext(path)); (enc == config.TOML && ext != ".toml") || (enc == config.YAML && ext == ".toml") {
		path = strings.TrimSuffix(path, filepath.Ext(path)) + "." + format
	}
	b, err := Render(cfg, enc)
	if err != nil {
		return "", err
	}
	w.note("Review", string(b))
	ok, err := w.confirm("Write this configuration to "+path+"?", "", true)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", ErrAborted
	}
	force := w.opts.Force
	if _, statErr := os.Stat(path); statErr == nil && !force {
		over, err := w.confirm(path+" already exists. Overwrite it?", "", false)
		if err != nil {
			return "", err
		}
		if !over {
			return "", ErrAborted
		}
		force = true
	}
	if err := WriteConfigFile(path, b, force); err != nil {
		return "", err
	}
	w.note("Saved", path+" (permissions 0600)")

	if w.opts.Check != nil {
		run, err := w.confirm("Check connectivity now?", "Verifies credentials for each source and that each destination is reachable and writable (initializes keyrings).", true)
		if err != nil {
			return path, err
		}
		if run {
			if err := w.opts.Check(w.ctx, path); err != nil {
				w.note("Some checks failed", err.Error()+"\nFix the configuration and re-run `bilge-pump doctor`.")
				return path, nil //nolint:nilerr // check failures are shown to the user; the config is already written

			}
		}
	}
	if w.opts.FirstBackup != nil {
		choice := "dry-run"
		if err := w.ui.run(huh.NewGroup(huh.NewSelect[string]().Title("Run the first backup?").Options(
			huh.NewOption("Dry run (discover and plan only)", "dry-run"),
			huh.NewOption("Yes, back up now", "real"),
			huh.NewOption("Not now", "none"),
		).Value(&choice))); err != nil {
			return path, err
		}
		if choice != "none" {
			if err := w.opts.FirstBackup(w.ctx, path, choice == "dry-run"); err != nil {
				return path, err
			}
		}
	}
	w.note("Next steps", "  bilge-pump doctor          check everything\n  bilge-pump backup          run a backup now\n  bilge-pump daemon          run the schedules\n  bilge-pump server          run the web console")
	return path, nil
}

// WriteConfigFile writes data with 0600 permissions, refusing to replace an
// existing file unless force is set.
func WriteConfigFile(path string, data []byte, force bool) error {
	flags := os.O_CREATE | os.O_WRONLY | os.O_TRUNC
	if !force {
		flags |= os.O_EXCL
	}
	if dir := filepath.Dir(path); dir != "." && dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(path, flags, 0o600)
	if errors.Is(err, os.ErrExist) {
		return fmt.Errorf("%s already exists (use --force to overwrite)", path)
	}
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
