package github

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/url"
	"path"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/provider"
	"github.com/bogware/bilge-pump/internal/redact"
)

// maxAttachments bounds the attachments downloaded per unit.
const maxAttachments = 20000

// attachmentCollector gathers user-uploaded file URLs referenced from
// issue, pull request, comment, discussion and release bodies.
type attachmentCollector struct {
	re      *regexp.Regexp
	webHost string
	mu      sync.Mutex
	urls    map[string]string // url -> first source
}

func newAttachmentCollector(webHost string) *attachmentCollector {
	h := regexp.QuoteMeta(webHost)
	pattern := `https://(?:` + h + `(?::[0-9]+)?|github\.com)/(?:user-attachments/(?:assets|files)/|[A-Za-z0-9_.\-]+/[A-Za-z0-9_.\-]+/(?:assets|files)/)[^\s)"'<>\]]+` +
		`|https://(?:private-)?user-images\.githubusercontent\.com/[^\s)"'<>\]]+`
	return &attachmentCollector{re: regexp.MustCompile(pattern), webHost: webHost, urls: map[string]string{}}
}

func (c *attachmentCollector) scan(source, text string) {
	if text == "" {
		return
	}
	for _, m := range c.re.FindAllString(text, -1) {
		m = strings.TrimRight(m, ".,;:!?")
		c.mu.Lock()
		if _, ok := c.urls[m]; !ok && len(c.urls) < maxAttachments {
			c.urls[m] = source
		}
		c.mu.Unlock()
	}
}

// download fetches every collected URL and writes an index stream mapping
// original URLs to workspace paths.
func (c *attachmentCollector) download(ctx context.Context, x *exporter) error {
	c.mu.Lock()
	urls := make([]string, 0, len(c.urls))
	for u := range c.urls {
		urls = append(urls, u)
	}
	c.mu.Unlock()
	sort.Strings(urls)
	rw, err := x.w.Records(model.ArtifactAttachments, "attachments")
	if err != nil {
		return err
	}
	defer rw.Close()
	failed := 0
	was := previousFiles(provider.PreviousOf(x.w))
	for _, u := range urls {
		if p := was[u]; p != "" && provider.ReuseAttachment(x.w, model.ArtifactAttachments, p, -1) {
			if err := rw.Write(obj{"url": u, "source": c.urls[u], "path": p}); err != nil {
				return err
			}
			continue
		}
		sum := sha256.Sum256([]byte(u))
		base := "file"
		if pu, err := url.Parse(u); err == nil {
			base = sanitizeFileName(path.Base(pu.Path))
		}
		name := "user-attachments/" + hex.EncodeToString(sum[:8]) + "-" + base
		p, err := x.attach(ctx, model.ArtifactAttachments, name, u, "")
		rec := obj{"url": u, "source": c.urls[u]}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			failed++
			rec["error"] = redact.Error(err)
		} else {
			rec["path"] = p
		}
		if err := rw.Write(rec); err != nil {
			return err
		}
	}
	if failed > 0 {
		x.w.Warn("%d of %d attachments could not be downloaded (private attachments may require browser authentication); original URLs are kept in attachments.jsonl", failed, len(urls))
	}
	return rw.Close()
}
