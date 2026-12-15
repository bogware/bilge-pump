package azuredevops

import (
	"bytes"
	"encoding/json"
	"strconv"
	"time"

	"github.com/bogware/bilge-pump/internal/model"
	"github.com/bogware/bilge-pump/internal/provider"
)

// previousItems finds the revisions, comments and attachments of work items
// that have not changed since the previous capture. Work items come 200 to
// a request, but these take several requests per item.
type previousItems struct {
	prev                       *provider.Previous
	items, revisions, comments *provider.PreviousRecords
}

func newPreviousItems(prev *provider.Previous) *previousItems {
	return &previousItems{
		prev: prev,
		items: prev.Records("work_items", func(b []byte) (string, error) {
			var r struct {
				WorkItem struct {
					ID int `json:"id"`
				} `json:"workItem"`
			}
			err := json.Unmarshal(b, &r)
			return strconv.Itoa(r.WorkItem.ID), err
		}),
		revisions: prev.Records("work_item_revisions", func(b []byte) (string, error) {
			var r struct {
				ID int `json:"id"`
			}
			err := json.Unmarshal(b, &r)
			return strconv.Itoa(r.ID), err
		}),
		comments: prev.Records("work_item_comments", func(b []byte) (string, error) {
			var r struct {
				WorkItemID int `json:"workItemId"`
			}
			err := json.Unmarshal(b, &r)
			return strconv.Itoa(r.WorkItemID), err
		}),
	}
}

func (p *previousItems) close() {
	p.items.Close()
	p.revisions.Close()
	p.comments.Close()
}

// previousItem is what the previous capture holds for an unchanged item.
type previousItem struct {
	revisions, comments []json.RawMessage
	attachments         map[string]attachmentRef // by URL
}

// unchanged returns the previous details of wi if its revision is the same,
// or nil. Every change to a work item, including a new comment, makes a new
// revision. Edits to an existing comment don't; full captures see those.
func (p *previousItems) unchanged(wi workItem) *previousItem {
	key := strconv.Itoa(wi.ID)
	was, ok := p.items.Get(key)
	if !ok || len(was) != 1 {
		return nil
	}
	var rec workItemRecord
	var old workItem
	if json.Unmarshal(was[0], &rec) != nil || json.Unmarshal(rec.WorkItem, &old) != nil || old.Rev != wi.Rev {
		return nil
	}
	var changed time.Time
	if json.Unmarshal(old.Fields["System.ChangedDate"], &changed) != nil || !p.prev.Settled(changed) ||
		fieldInt(old.Fields, "System.CommentCount") != fieldInt(wi.Fields, "System.CommentCount") {
		return nil
	}
	it := &previousItem{attachments: map[string]attachmentRef{}}
	if it.revisions, ok = p.revisions.Get(key); !ok || (wi.Rev > 1 && len(it.revisions) == 0) {
		return nil
	}
	if it.comments, ok = p.comments.Get(key); !ok || (fieldInt(wi.Fields, "System.CommentCount") > 0 && len(it.comments) == 0) {
		return nil
	}
	for _, a := range rec.Attachments {
		it.attachments[a.URL] = a
	}
	return it
}

// attachment stores an attachment of the previous capture again.
func (it *previousItem) attachment(w provider.MetadataWriter, url string) (attachmentRef, bool) {
	if it == nil {
		return attachmentRef{}, false
	}
	ref, ok := it.attachments[url]
	if !ok {
		return ref, false
	}
	size := ref.Size
	if size == 0 {
		size = -1 // not reported
	}
	return ref, provider.ReuseAttachment(w, model.ArtifactWorkItems, ref.Path, size)
}

// previousPulls finds closed pull requests that have not changed since the
// previous capture.
type previousPulls struct {
	prev  *provider.Previous
	pulls *provider.PreviousRecords
}

func newPreviousPulls(prev *provider.Previous) *previousPulls {
	return &previousPulls{prev: prev, pulls: prev.Records("pull_requests", func(b []byte) (string, error) {
		var r struct {
			PullRequest struct {
				ID int `json:"pullRequestId"`
			} `json:"pullRequest"`
		}
		err := json.Unmarshal(b, &r)
		return strconv.Itoa(r.PullRequest.ID), err
	})}
}

func (p *previousPulls) close() { p.pulls.Close() }

// closed returns the previous record of a pull request that was closed then
// and is listed with exactly the same properties now. Active ones are
// always read again: comments leave no trace in the listing.
func (p *previousPulls) closed(id int, now json.RawMessage) (pullRequestRecord, bool) {
	var rec pullRequestRecord
	was, ok := p.pulls.Get(strconv.Itoa(id))
	if !ok || len(was) != 1 || json.Unmarshal(was[0], &rec) != nil {
		return rec, false
	}
	var pr struct {
		Status     string    `json:"status"`
		ClosedDate time.Time `json:"closedDate"`
	}
	if json.Unmarshal(now, &pr) != nil || (pr.Status != "completed" && pr.Status != "abandoned") || !p.prev.Settled(pr.ClosedDate) ||
		p.prev.Warned("PR "+strconv.Itoa(id)+" ") {
		return rec, false
	}
	var a, b bytes.Buffer
	if json.Compact(&a, rec.PullRequest) != nil || json.Compact(&b, now) != nil || !bytes.Equal(a.Bytes(), b.Bytes()) {
		return rec, false
	}
	return rec, true
}

func writeRaw(w provider.RecordWriter, recs []json.RawMessage) error {
	for _, r := range recs {
		if err := w.Write(r); err != nil {
			return err
		}
	}
	return nil
}
