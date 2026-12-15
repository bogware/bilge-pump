package github

import (
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/provider"
)

// previousPulls finds the reviews and commits of pull requests that have
// not changed since the previous capture. Both take a request each per pull
// request, by far the largest share of an export.
type previousPulls struct {
	prev                    *provider.Previous
	pulls, reviews, commits *provider.PreviousRecords
}

func newPreviousPulls(prev *provider.Previous) *previousPulls {
	byField := func(f string) func([]byte) (string, error) {
		return func(b []byte) (string, error) {
			var o map[string]json.RawMessage
			err := json.Unmarshal(b, &o)
			return string(o[f]), err
		}
	}
	return &previousPulls{
		prev:    prev,
		pulls:   prev.Records("pull_requests", byField("number")),
		reviews: prev.Records("pull_request_reviews", byField("pull_number")),
		commits: prev.Records("pull_request_commits", byField("pull_number")),
	}
}

func (p *previousPulls) close() {
	p.pulls.Close()
	p.reviews.Close()
	p.commits.Close()
}

// unchanged reports whether the previous reviews and commits of pull
// request now are still good.
func (p *previousPulls) unchanged(now obj) bool {
	n := num(now, "number")
	was, ok := p.pulls.Get(strconv.FormatInt(n, 10))
	if !ok || len(was) != 1 || p.reviews == nil || p.commits == nil {
		return false
	}
	old, err := decodeObj(was[0])
	return err == nil && p.prev.Settled(parseTime(str(old, "updated_at"))) &&
		str(old, "updated_at") == str(now, "updated_at") && str(old, "head", "sha") == str(now, "head", "sha") &&
		!p.prev.Warned(fmt.Sprintf("pull request #%d not captured", n))
}

// copyTo writes the previous reviews and commits of pull request n. ok is
// false, and nothing was written, when they could not be read.
func (p *previousPulls) copyTo(x *exporter, n int64, reviews, commits provider.RecordWriter) (ok bool, err error) {
	key := strconv.FormatInt(n, 10)
	rs, ok1 := p.reviews.Get(key)
	cs, ok2 := p.commits.Get(key)
	if !ok1 || !ok2 {
		return false, nil
	}
	for _, r := range rs {
		o, err := decodeObj(r)
		if err != nil {
			return true, err
		}
		x.scan("review", o, "body")
		if err := reviews.Write(r); err != nil {
			return true, err
		}
	}
	for _, c := range cs {
		if err := commits.Write(c); err != nil {
			return true, err
		}
	}
	return true, nil
}

// previousFiles maps the URL of each file that the previous capture
// downloaded to where it stored it. The URLs contain random IDs: new content
// gets a new URL.
func previousFiles(prev *provider.Previous) map[string]string {
	files := map[string]string{}
	prev.Records("attachments", func(b []byte) (string, error) {
		var r struct {
			URL  string `json:"url"`
			Path string `json:"path"`
		}
		err := json.Unmarshal(b, &r)
		if r.Path != "" {
			files[r.URL] = r.Path
		}
		return "", err
	}).Close()
	return files
}

// previousAssets maps the ID of each release asset of the previous capture
// to its record.
func previousAssets(prev *provider.Previous) map[string]obj {
	assets := map[string]obj{}
	prev.Records("releases", func(b []byte) (string, error) {
		o, err := decodeObj(b)
		raw, _ := o["assets"].([]any)
		for _, a := range raw {
			if a, ok := a.(map[string]any); ok {
				assets[str(a, "id")] = a
			}
		}
		return "", err
	}).Close()
	return assets
}

// reuseAsset stores a release asset of the previous capture again. Assets
// can't be changed, only replaced by one with another ID.
func (x *exporter) reuseAsset(was map[string]obj, asset obj) bool {
	old := was[str(asset, "id")]
	p := str(old, "bilge_pump_attachment")
	if p == "" || str(old, "updated_at") != str(asset, "updated_at") || !provider.ReuseAttachment(x.w, model.ArtifactReleaseAssets, p, num(asset, "size")) {
		return false
	}
	asset["bilge_pump_attachment"] = p
	return true
}
