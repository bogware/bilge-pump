package azuredevops

import (
	"encoding/json"
	"time"
)

type projectRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type project struct {
	ID             string          `json:"id"`
	Name           string          `json:"name"`
	Description    string          `json:"description,omitempty"`
	State          string          `json:"state,omitempty"`
	Visibility     string          `json:"visibility,omitempty"`
	LastUpdateTime time.Time       `json:"lastUpdateTime,omitzero"`
	Capabilities   json.RawMessage `json:"capabilities,omitempty"`
}

// process returns the project's process template ID and name, when the
// project was read with its capabilities.
func (pr *project) process() (id, name string) {
	var caps struct {
		ProcessTemplate struct {
			TemplateTypeID string `json:"templateTypeId"`
			TemplateName   string `json:"templateName"`
		} `json:"processTemplate"`
	}
	if len(pr.Capabilities) == 0 || json.Unmarshal(pr.Capabilities, &caps) != nil {
		return "", ""
	}
	return caps.ProcessTemplate.TemplateTypeID, caps.ProcessTemplate.TemplateName
}

type repository struct {
	ID              string     `json:"id"`
	Name            string     `json:"name"`
	URL             string     `json:"url"`
	DefaultBranch   string     `json:"defaultBranch"`
	Size            int64      `json:"size"`
	RemoteURL       string     `json:"remoteUrl"`
	SSHURL          string     `json:"sshUrl"`
	WebURL          string     `json:"webUrl"`
	IsDisabled      bool       `json:"isDisabled"`
	IsFork          bool       `json:"isFork"`
	IsInMaintenance bool       `json:"isInMaintenance"`
	Project         projectRef `json:"project"`
}

type wiki struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Type         string `json:"type"` // projectWiki | codeWiki
	RepositoryID string `json:"repositoryId"`
	// RepositoryName is filled in by bilge-pump for code wikis so they can be
	// re-published against the restored repository.
	RepositoryName string `json:"repositoryName,omitempty"`
	MappedPath     string `json:"mappedPath"`
	RemoteURL      string `json:"remoteUrl"`
	ProjectID      string `json:"projectId"`
	Versions       []struct {
		Version string `json:"version"`
	} `json:"versions,omitempty"`
}

// workItem is the subset of a work item used during export and import.
type workItem struct {
	ID        int                        `json:"id"`
	Rev       int                        `json:"rev"`
	Fields    map[string]json.RawMessage `json:"fields"`
	Relations []relation                 `json:"relations,omitempty"`
	URL       string                     `json:"url,omitempty"`
}

type relation struct {
	Rel        string         `json:"rel"`
	URL        string         `json:"url"`
	Attributes map[string]any `json:"attributes,omitempty"`
}

// attachmentRef links an exported work item attachment to its stored file.
type attachmentRef struct {
	URL  string `json:"url"`
	Name string `json:"name"`
	Path string `json:"path"`
	Size int64  `json:"size,omitempty"`
}

// workItemRecord is one line of metadata/work_items.jsonl.
type workItemRecord struct {
	WorkItem    json.RawMessage `json:"workItem"`
	Attachments []attachmentRef `json:"attachments,omitempty"`
}

// pullRequestRecord is one line of metadata/pull_requests.jsonl.
type pullRequestRecord struct {
	PullRequest  json.RawMessage   `json:"pullRequest"`
	Threads      []json.RawMessage `json:"threads,omitempty"`
	Iterations   []json.RawMessage `json:"iterations,omitempty"`
	WorkItemRefs []json.RawMessage `json:"workItemRefs,omitempty"`
	Labels       []json.RawMessage `json:"labels,omitempty"`
}

// secretRecord is one line of metadata/secrets.jsonl. Values are never stored.
type secretRecord struct {
	Scope string `json:"scope"` // e.g. "variableGroup:Prod", "buildDefinition:CI"
	Name  string `json:"name"`
}
