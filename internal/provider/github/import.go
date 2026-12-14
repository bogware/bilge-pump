package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bogware/bilge-pump/internal/gitrefs"
	"github.com/bogware/bilge-pump/internal/guard"
	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/provider"
	"github.com/bogware/bilge-pump/internal/redact"
)

// importer restores metadata into one target unit.
type importer struct {
	p    *Provider
	a    *api
	t    model.Unit
	kind model.ArtifactSet
	r    provider.MetadataReader
	opts provider.ImportOptions
	rep  *provider.ImportReport
	dry  bool

	// restored maps source issue/PR numbers to target numbers.
	restored map[int64]int64
	// milestones maps source milestone numbers to target numbers.
	milestones map[int64]int64
	// missing is set by dry runs whose target does not exist yet: target
	// reads come back empty and the report counts what would be created.
	missing bool
	// draftPRs lists pull requests opened as drafts (instead of ready for
	// review) so code owners were not asked for reviews.
	draftPRs []int64
}

// Import implements provider.Provider.
func (p *Provider) Import(ctx context.Context, target model.Unit, kinds model.ArtifactSet, r provider.MetadataReader, opts provider.ImportOptions) (*provider.ImportReport, error) {
	owner := target.Owner
	if target.Type == model.UnitGist {
		if o := repoExtra(target, "owner"); o != "" {
			owner = o
		}
	}
	a, err := p.auth.forOwner(ctx, owner)
	if err != nil {
		return nil, err
	}
	im := &importer{
		p: p, a: a, t: target, kind: kinds, r: r, opts: opts,
		rep: provider.NewImportReport(), dry: opts.DryRun,
		restored: map[int64]int64{}, milestones: map[int64]int64{},
	}
	if im.dry {
		im.rep.Warnings = append(im.rep.Warnings, "dry run: no changes were made; counts show what would be created")
	}
	// Every write of this import must go to the target, and the target must
	// be bilge-pump's: created by it or adopted, never a backup source.
	res, exists, err := p.liveResource(ctx, a, target)
	if err != nil {
		return nil, err
	}
	g := guard.FromContext(ctx)
	switch {
	case im.dry && !exists:
		im.warn("dry run: %s does not exist yet; a real restore creates it first", res)
		im.missing = true
		if target.Type == model.UnitRepo {
			im.a = a.withAbsent(im.repoPath())
		}
	case im.dry:
		if err := g.CheckWrite(res); err != nil {
			im.warn("dry run: a real restore would be refused: %v", err)
		}
	case !exists:
		return nil, fmt.Errorf("github: restore target %s does not exist", res)
	default:
		if err := g.CheckWrite(res); err != nil {
			return nil, fmt.Errorf("github: refusing to restore metadata into %s: %w", res, err)
		}
	}
	ctx = guard.WithScope(ctx, res)
	switch target.Type {
	case model.UnitRepo, "":
		err = im.repo(ctx)
	case model.UnitOrg:
		err = im.org(ctx)
	case model.UnitGist:
		err = im.gist(ctx)
	default:
		return nil, fmt.Errorf("github: cannot import into unit type %q", target.Type)
	}
	if err != nil {
		return im.rep, err
	}
	im.finish()
	return im.rep, nil
}

// liveResource looks up the import target and returns it as a guard
// resource with its immutable ID and git URLs. exists is false when the
// target is missing (404).
func (p *Provider) liveResource(ctx context.Context, a *api, target model.Unit) (guard.Resource, bool, error) {
	var path string
	switch target.Type {
	case model.UnitOrg:
		path = esc("orgs", target.Owner)
	case model.UnitGist:
		path = esc("gists", target.Name)
	default:
		path = esc("repos", target.Owner, target.Name)
	}
	var raw json.RawMessage
	ok, err := a.exists(ctx, path, &raw)
	if err != nil {
		return guard.Resource{}, false, fmt.Errorf("looking up restore target: %w", err)
	}
	if !ok {
		return p.unitResource(model.Unit{Type: target.Type, Owner: target.Owner, Name: target.Name}), false, nil
	}
	o, err := decodeObj(raw)
	if err != nil {
		return guard.Resource{}, false, err
	}
	var live model.Unit
	switch target.Type {
	case model.UnitOrg:
		live = model.Unit{Type: model.UnitOrg, Owner: str(o, "login"), ID: str(o, "id")}
	case model.UnitGist:
		live = p.gistUnit(o)
	default:
		live = p.repoUnit(o)
	}
	return p.unitResource(live), true, nil
}

func (im *importer) created(k model.ArtifactKind) { im.rep.Created[k]++ }
func (im *importer) skipped(k model.ArtifactKind) { im.rep.Skipped[k]++ }

func (im *importer) warn(format string, args ...any) {
	im.rep.Warnings = append(im.rep.Warnings, redact.String(fmt.Sprintf(format, args...)))
}

func (im *importer) manual(format string, args ...any) {
	im.rep.ManualSteps = append(im.rep.ManualSteps, redact.String(fmt.Sprintf(format, args...)))
}

// send performs a mutating request unless this is a dry run.
func (im *importer) send(ctx context.Context, method, path string, body, out any) error {
	if im.dry && mutating(method) {
		return nil
	}
	_, err := im.a.do(ctx, method, path, body, out)
	return err
}

// mutate runs a GraphQL mutation unless this is a dry run.
func (im *importer) mutate(ctx context.Context, q string, vars map[string]any, out any) error {
	if im.dry {
		return nil
	}
	return im.a.graphql(ctx, q, vars, out)
}

// step runs a restore step; failures become warnings so one broken artifact
// does not abort the rest of the restore. Context cancellation aborts.
func (im *importer) step(ctx context.Context, kind model.ArtifactKind, fn func(context.Context) error) error {
	if !im.kind.Has(kind) {
		return nil
	}
	if err := fn(ctx); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		im.skipped(kind)
		im.warn("restoring %s: %v", kind, err)
	}
	return nil
}

func (im *importer) repoPath(parts ...string) string {
	return esc(append([]string{"repos", im.t.Owner, im.t.Name}, parts...)...)
}

// finish adds report entries collected during the import.
func (im *importer) finish() {
	if len(im.draftPRs) > 0 {
		nums := make([]string, len(im.draftPRs))
		for i, n := range im.draftPRs {
			nums[i] = "#" + strconv.FormatInt(n, 10)
		}
		im.manual("pull requests %s were open and ready for review in the source; they were restored as drafts so nobody was asked for a review: mark them ready for review when appropriate", strings.Join(nums, ", "))
	}
}

// mappedUser returns the target login that UserMap explicitly maps login
// to. A mapping is the operator's consent to involve that user.
func (im *importer) mappedUser(login string) (string, bool) {
	if login == "" {
		return "", false
	}
	if v, ok := im.opts.UserMap[login]; ok && v != "" {
		return v, true
	}
	if v, ok := im.opts.UserMap[strings.ToLower(login)]; ok && v != "" {
		return v, true
	}
	return "", false
}

// involve returns the target login to assign, invite or add for a source
// login: with NotifyUsers any (mapped) login, otherwise only users UserMap
// maps explicitly.
func (im *importer) involve(login string) (string, bool) {
	if im.opts.NotifyUsers {
		l := im.mapUser(login)
		return l, l != ""
	}
	return im.mappedUser(login)
}

// mapUser maps a source login to a target login.
func (im *importer) mapUser(login string) string {
	if login == "" {
		return ""
	}
	if v, ok := im.opts.UserMap[login]; ok {
		return v
	}
	if v, ok := im.opts.UserMap[strings.ToLower(login)]; ok {
		return v
	}
	return login
}

// mentionRE matches @mentions that GitHub would turn into notifications.
var mentionRE = regexp.MustCompile("(^|[^A-Za-z0-9_`/])@([A-Za-z0-9][A-Za-z0-9-]{0,38})")

// neutralize prevents restored text from notifying every mentioned user by
// inserting a word joiner after "@" (rendered invisibly).
func (im *importer) neutralize(s string) string {
	s = mentionRE.ReplaceAllString(s, "${1}@\u2060${2}")
	return im.neutralizeRefs(s)
}

// neutralizeRefs stops references to other repositories in restored text
// from adding events to (or closing) their issues: restored text often
// points at the source repository, which must not be written to.
func (im *importer) neutralizeRefs(s string) string {
	return gitrefs.NeutralizeGitHub(im.p.ep.WebHost, im.t.Owner, im.t.Name, s)
}

// header returns the attribution line for restored content.
func (im *importer) header(login, created string) string {
	if !im.opts.Attribution {
		return ""
	}
	if login == "" {
		login = "ghost"
	}
	ts := created
	if t := parseTime(created); !t.IsZero() {
		ts = t.UTC().Format(time.RFC3339)
	}
	return fmt.Sprintf("> Originally created by `@%s` on %s — restored by bilge-pump\n\n", login, ts)
}

func marker(src string) string {
	if src == "" {
		return ""
	}
	return "\n\n<!-- bilge-pump:source=" + src + " -->"
}

var markerRE = regexp.MustCompile(`<!-- bilge-pump:source=(\S+) -->`)

// ---------------------------------------------------------------------------
// Repository restore
// ---------------------------------------------------------------------------

func (im *importer) repo(ctx context.Context) error {
	if im.t.Name == "" {
		return errors.New("github: target repository name is empty")
	}
	steps := []struct {
		kind model.ArtifactKind
		fn   func(context.Context) error
	}{
		{model.ArtifactSettings, im.repoSettings},
		{model.ArtifactRepoTopics, im.repoTopics},
		{model.ArtifactLabels, im.repoLabels},
		{model.ArtifactPipelines, im.repoPipelines},
		{model.ArtifactVariables, im.repoVariables},
		{model.ArtifactSecrets, im.repoSecrets},
		{model.ArtifactEnvironments, im.repoEnvironments},
	}
	for _, s := range steps {
		if err := im.step(ctx, s.kind, s.fn); err != nil {
			return err
		}
	}
	if im.kind.Has(model.ArtifactIssues) || im.kind.Has(model.ArtifactPullRequests) {
		if err := im.issuesAndPulls(ctx); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			im.warn("restoring issues and pull requests: %v", err)
		}
	}
	steps = []struct {
		kind model.ArtifactKind
		fn   func(context.Context) error
	}{
		{model.ArtifactReleases, im.repoReleases},
		{model.ArtifactCommitComments, im.repoCommitComments},
		{model.ArtifactWebhooks, im.repoWebhooks},
		{model.ArtifactDeployKeys, im.repoDeployKeys},
		{model.ArtifactPermissions, im.repoPermissions},
		{model.ArtifactDiscussions, im.repoDiscussions},
		{model.ArtifactProjects, im.repoProjects},
		{model.ArtifactBranchPolicies, im.repoBranchPolicies},
	}
	for _, s := range steps {
		if err := im.step(ctx, s.kind, s.fn); err != nil {
			return err
		}
	}
	im.notRestorable()
	if im.kind.Has(model.ArtifactWiki) {
		im.manual("GitHub only accepts wiki pushes after the wiki exists: if the wiki push failed, create any page in the web UI of %s/%s and re-run the restore with --kinds wiki", im.t.Owner, im.t.Name)
	}
	return nil
}

// notRestorable records kinds that are backed up for reference only.
func (im *importer) notRestorable() {
	notes := map[model.ArtifactKind]string{
		model.ArtifactSecurity:    "security alert history cannot be imported; re-run code scanning / Dependabot on the restored repository",
		model.ArtifactAttachments: "user attachments are preserved in the backup (metadata/attachments); restored bodies keep the original attachment URLs",
		model.ArtifactAuditLog:    "audit log events are preserved in the backup for reference and cannot be imported",
		model.ArtifactPackages:    "package metadata is preserved for reference; republish packages from your build pipelines",
	}
	for _, k := range []model.ArtifactKind{model.ArtifactSecurity, model.ArtifactAttachments, model.ArtifactAuditLog, model.ArtifactPackages} {
		if im.kind.Has(k) {
			im.skipped(k)
			im.manual("%s", notes[k])
		}
	}
}

// ---------------------------------------------------------------------------
// Issues and pull requests
// ---------------------------------------------------------------------------

type thread struct {
	number int64
	isPR   bool
	rec    obj
}

type timed struct {
	at   string
	body string
}

// loadGrouped reads a stream into records grouped by an integer key field.
func (im *importer) loadGrouped(name, key string) (map[int64][]obj, error) {
	out := map[int64][]obj{}
	err := im.r.Records(name, func(dec func(any) error) error {
		var o obj
		if err := dec(&o); err != nil {
			return err
		}
		n := num(o, key)
		out[n] = append(out[n], o)
		return nil
	})
	return out, err
}

func (im *importer) loadAll(name string) ([]obj, error) {
	var out []obj
	err := im.r.Records(name, func(dec func(any) error) error {
		var o obj
		if err := dec(&o); err != nil {
			return err
		}
		out = append(out, o)
		return nil
	})
	return out, err
}

func (im *importer) issuesAndPulls(ctx context.Context) error {
	var threads []thread
	if im.kind.Has(model.ArtifactIssues) {
		issues, err := im.loadAll("issues")
		if err != nil {
			return err
		}
		for _, o := range issues {
			threads = append(threads, thread{number: num(o, "number"), rec: o})
		}
	}
	if im.kind.Has(model.ArtifactPullRequests) {
		prs, err := im.loadAll("pull_requests")
		if err != nil {
			return err
		}
		for _, o := range prs {
			threads = append(threads, thread{number: num(o, "number"), isPR: true, rec: o})
		}
	}
	if len(threads) == 0 {
		return nil
	}
	// Creating in original number order keeps numbers aligned when the
	// target repository is empty.
	sort.Slice(threads, func(i, j int) bool { return threads[i].number < threads[j].number })

	comments, err := im.loadGrouped("issue_comments", "issue_number")
	if err != nil {
		return err
	}
	reviewComments, err := im.loadGrouped("pull_request_review_comments", "pull_number")
	if err != nil {
		return err
	}
	reviews, err := im.loadGrouped("pull_request_reviews", "pull_number")
	if err != nil {
		return err
	}

	// Existing restored items (idempotency) and branches in the target.
	done := map[string]int64{}
	if err := im.a.list(ctx, withQuery(im.repoPath("issues"), "state", "all"), "", func(raw json.RawMessage) error {
		o, err := decodeObj(raw)
		if err != nil {
			return err
		}
		if m := markerRE.FindStringSubmatch(str(o, "body")); m != nil {
			done[m[1]] = num(o, "number")
		}
		return nil
	}); err != nil && !isNotFound(err) && statusOf(err) != http.StatusGone {
		return fmt.Errorf("listing target issues: %w", err)
	}
	branches := map[string]bool{}
	if err := im.a.list(ctx, im.repoPath("branches"), "", func(raw json.RawMessage) error {
		o, err := decodeObj(raw)
		if err != nil {
			return err
		}
		branches[str(o, "name")] = true
		return nil
	}); err != nil {
		im.warn("listing target branches: %v", err)
	}
	labelReady := false
	for _, th := range threads {
		if err := ctx.Err(); err != nil {
			return err
		}
		kind := model.ArtifactIssues
		if th.isPR {
			kind = model.ArtifactPullRequests
		}
		src := str(th.rec, "html_url")
		if n, ok := done[src]; ok {
			im.restored[th.number] = n
			im.skipped(kind)
			continue
		}
		var err error
		var newNum int64
		if th.isPR {
			if !labelReady {
				im.ensureLabel(ctx, "bilge-pump:restored-pr", "c5def5", "Pull request restored as an issue by bilge-pump")
				labelReady = true
			}
			newNum, err = im.restorePull(ctx, th.rec, branches)
		} else {
			newNum, err = im.restoreIssue(ctx, th.rec)
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			im.skipped(kind)
			im.warn("%s #%d: %v", kind, th.number, err)
			continue
		}
		im.created(kind)
		im.restored[th.number] = newNum
		// Conversation, in chronological order.
		var conv []timed
		for _, c := range comments[th.number] {
			conv = append(conv, timed{str(c, "created_at"), im.header(str(c, "user", "login"), str(c, "created_at")) + im.neutralize(str(c, "body"))})
		}
		if th.isPR {
			for _, rv := range reviews[th.number] {
				state := str(rv, "state")
				body := str(rv, "body")
				if body == "" && state != "APPROVED" && state != "CHANGES_REQUESTED" {
					continue
				}
				at := str(rv, "submitted_at")
				conv = append(conv, timed{at, im.header(str(rv, "user", "login"), at) + fmt.Sprintf("**Review: %s**\n\n", strings.ReplaceAll(strings.ToLower(state), "_", " ")) + im.neutralize(body)})
			}
			for _, rc := range reviewComments[th.number] {
				loc := str(rc, "path")
				if l := str(rc, "line"); l != "" {
					loc += ":" + l
				} else if l := str(rc, "original_line"); l != "" {
					loc += ":" + l
				}
				at := str(rc, "created_at")
				conv = append(conv, timed{at, im.header(str(rc, "user", "login"), at) + fmt.Sprintf("**Review comment on `%s`** (commit `%s`)\n\n", loc, shortSHA(str(rc, "original_commit_id"))) + im.neutralize(str(rc, "body"))})
			}
		}
		sort.SliceStable(conv, func(i, j int) bool { return conv[i].at < conv[j].at })
		for _, c := range conv {
			if newNum == 0 && !im.dry {
				break
			}
			if err := im.send(ctx, http.MethodPost, im.repoPath("issues", strconv.FormatInt(newNum, 10), "comments"), obj{"body": c.body}, nil); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				im.warn("comment on #%d: %v", newNum, err)
			}
		}
		if err := im.finishThread(ctx, th, newNum); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			im.warn("finalizing #%d: %v", newNum, err)
		}
	}
	return nil
}

func shortSHA(s string) string {
	if len(s) > 10 {
		return s[:10]
	}
	return s
}

func labelNames(o obj) []string {
	var out []string
	for _, l := range arr(o, "labels") {
		if n := str(l, "name"); n != "" {
			out = append(out, n)
		}
	}
	return out
}

// assignees returns the target assignees of a restored issue or pull
// request. Assigning notifies, so unless NotifyUsers is set only users
// explicitly mapped in UserMap are assigned.
func (im *importer) assignees(o obj) []string {
	var out []string
	for _, a := range arr(o, "assignees") {
		if l, ok := im.involve(str(a, "login")); ok {
			out = append(out, l)
		}
	}
	return out
}

func (im *importer) milestoneFor(o obj) any {
	if m := sub(o, "milestone"); m != nil {
		if n, ok := im.milestones[num(m, "number")]; ok {
			return n
		}
	}
	return nil
}

// createIssue creates an issue, retrying without assignees when they are
// not valid in the target.
func (im *importer) createIssue(ctx context.Context, body obj) (int64, error) {
	var out struct {
		Number int64 `json:"number"`
	}
	err := im.send(ctx, http.MethodPost, im.repoPath("issues"), body, &out)
	if statusOf(err) == http.StatusUnprocessableEntity && body["assignees"] != nil {
		delete(body, "assignees")
		err = im.send(ctx, http.MethodPost, im.repoPath("issues"), body, &out)
	}
	return out.Number, err
}

func (im *importer) restoreIssue(ctx context.Context, o obj) (int64, error) {
	body := im.header(str(o, "user", "login"), str(o, "created_at")) + im.neutralize(str(o, "body")) + marker(str(o, "html_url"))
	req := obj{"title": im.neutralizeRefs(str(o, "title")), "body": body}
	if l := labelNames(o); len(l) > 0 {
		req["labels"] = l
	}
	if as := im.assignees(o); len(as) > 0 {
		req["assignees"] = as
	}
	if m := im.milestoneFor(o); m != nil {
		req["milestone"] = m
	}
	return im.createIssue(ctx, req)
}

// restorePull recreates a pull request when its branches exist (or its head
// was preserved as a pull ref), otherwise as an issue labelled
// bilge-pump:restored-pr carrying the PR's metadata.
func (im *importer) restorePull(ctx context.Context, o obj, branches map[string]bool) (int64, error) {
	n := num(o, "number")
	head, base := str(o, "head", "ref"), str(o, "base", "ref")
	srcFull := strings.ToLower(im.opts.SourceUnit.Owner + "/" + im.opts.SourceUnit.Name)
	sameRepo := strings.ToLower(str(o, "head", "repo", "full_name")) == srcFull || im.opts.SourceUnit.Name == ""
	merged := str(o, "merged_at") != ""
	body := im.header(str(o, "user", "login"), str(o, "created_at")) + im.neutralize(str(o, "body")) + marker(str(o, "html_url"))
	if base != "" && branches[base] && !merged {
		useHead := ""
		if sameRepo && head != base && branches[head] {
			useHead = head
		} else if sha := im.pullRefSHA(ctx, n); sha != "" {
			// Head preserved as refs/bilge-pump/pull/N/head: give it a branch.
			br := fmt.Sprintf("bilge-pump/restored-pr-%d", n)
			if err := im.send(ctx, http.MethodPost, im.repoPath("git", "refs"), obj{"ref": "refs/heads/" + br, "sha": sha}, nil); err == nil || statusOf(err) == http.StatusUnprocessableEntity {
				useHead = br
			}
		}
		if useHead != "" {
			var out struct {
				Number int64 `json:"number"`
			}
			// Opening a pull request ready for review asks code owners for
			// reviews; drafts do not. Without NotifyUsers, open as a draft.
			draft := boolean(o, "draft") || !im.opts.NotifyUsers
			err := im.send(ctx, http.MethodPost, im.repoPath("pulls"), obj{
				"title": im.neutralizeRefs(str(o, "title")), "head": useHead, "base": base, "body": body,
				"draft": draft, "maintainer_can_modify": false,
			}, &out)
			if err == nil {
				if draft && !boolean(o, "draft") && str(o, "state") == "open" {
					im.draftPRs = append(im.draftPRs, out.Number)
				}
				return out.Number, nil
			}
			if statusOf(err) != http.StatusUnprocessableEntity {
				return 0, err
			}
			// e.g. "No commits between": fall back to an issue.
		}
	}
	state := str(o, "state")
	if merged {
		state = "merged"
	}
	meta := fmt.Sprintf("| | |\n|---|---|\n| State | %s |\n| Branches | `%s` → `%s` |\n| Head commit | `%s` |\n", state, head, base, str(o, "head", "sha"))
	if merged {
		meta += fmt.Sprintf("| Merged | %s by `%s` as `%s` |\n", str(o, "merged_at"), str(o, "merged_by", "login"), shortSHA(str(o, "merge_commit_sha")))
	}
	fallback := im.header(str(o, "user", "login"), str(o, "created_at")) + "_Pull request restored as an issue._\n\n" + meta + "\n" + im.neutralize(str(o, "body")) + marker(str(o, "html_url"))
	req := obj{"title": im.neutralizeRefs(str(o, "title")), "body": fallback, "labels": append(labelNames(o), "bilge-pump:restored-pr")}
	if as := im.assignees(o); len(as) > 0 {
		req["assignees"] = as
	}
	if m := im.milestoneFor(o); m != nil {
		req["milestone"] = m
	}
	num, err := im.createIssue(ctx, req)
	if err == nil {
		o["bilge_pump_restored_as_issue"] = true
	}
	return num, err
}

// pullRefSHA returns the commit of refs/bilge-pump/pull/N/head in the target, if
// the engine pushed pull refs.
func (im *importer) pullRefSHA(ctx context.Context, n int64) string {
	var ref struct {
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	if ok, _ := im.a.exists(ctx, im.repoPath("git", "ref", "bilge-pump", "pull", strconv.FormatInt(n, 10), "head"), &ref); ok {
		return ref.Object.SHA
	}
	return ""
}

// finishThread applies labels/milestone to PRs and closes / locks threads.
func (im *importer) finishThread(ctx context.Context, th thread, newNum int64) error {
	if newNum == 0 {
		return nil
	}
	ns := strconv.FormatInt(newNum, 10)
	asIssue := !th.isPR || boolean(th.rec, "bilge_pump_restored_as_issue")
	if th.isPR && !asIssue {
		patch := obj{}
		if l := labelNames(th.rec); len(l) > 0 {
			patch["labels"] = l
		}
		if m := im.milestoneFor(th.rec); m != nil {
			patch["milestone"] = m
		}
		if as := im.assignees(th.rec); len(as) > 0 {
			patch["assignees"] = as
		}
		if len(patch) > 0 {
			if err := im.send(ctx, http.MethodPatch, im.repoPath("issues", ns), patch, nil); err != nil {
				im.warn("labels/milestone on #%d: %v", newNum, err)
			}
		}
	}
	if str(th.rec, "state") == "closed" {
		patch := obj{"state": "closed"}
		if asIssue {
			if r := str(th.rec, "state_reason"); r != "" && !th.isPR {
				patch["state_reason"] = r
			} else if th.isPR {
				patch["state_reason"] = "completed"
			}
		}
		path := im.repoPath("issues", ns)
		if !asIssue {
			path = im.repoPath("pulls", ns)
		}
		if err := im.send(ctx, http.MethodPatch, path, patch, nil); err != nil {
			return err
		}
	}
	if boolean(th.rec, "locked") {
		lock := obj{}
		if r := str(th.rec, "active_lock_reason"); r != "" {
			lock["lock_reason"] = r
		}
		if err := im.send(ctx, http.MethodPut, im.repoPath("issues", ns, "lock"), lock, nil); err != nil {
			im.warn("locking #%d: %v", newNum, err)
		}
	}
	return nil
}

// ensureLabel creates a label if missing (errors are ignored: labels are
// cosmetic and creation fails harmlessly when it exists).
func (im *importer) ensureLabel(ctx context.Context, name, color, desc string) {
	_ = im.send(ctx, http.MethodPost, im.repoPath("labels"), obj{"name": name, "color": color, "description": desc}, nil)
}
