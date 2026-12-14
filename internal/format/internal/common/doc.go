// Package common holds helpers shared by the object-storage backed formats
// (bundle, archive, mirror): the snapshot document schema, sealed object
// I/O with integrity hashes, retention handling, listing and tar utilities.
//
// Storage layout shared by these formats:
//
//	units/<unitKey>/snapshots/<id>/snapshot.json   snapshot document (commit point)
//	units/<unitKey>/snapshots/<id>/state.json      mutable legal-hold / retention overlay
//	units/<unitKey>/snapshots/<id>/...             format specific payload objects
//	units/<unitKey>/lock                           writer lease
//	index/<id>.json                                id -> unit key pointer
//
// On encrypted destinations snapshot.json is authenticated: it records the
// keyring identity that wrote it (keyId) and an HMAC over its content (mac)
// keyed from that identity (see DocMAC). It lists every payload object with
// the SHA-256 of its stored bytes, so the MAC covers the whole snapshot.
// state.json is not authenticated; it only carries legal hold and extended
// retention, which never weaken what bilge-pump reads.
package common

import (
	"time"

	"github.com/bogware/bilge-pump/internal/model"
)

// DocFormatVersion is the snapshot.json schema version. Readers accept all
// versions <= this value. Version 2 added keyId and mac.
const DocFormatVersion = 2

// Key layout.
const (
	UnitsPrefix = "units/"
	IndexPrefix = "index/"
	DocName     = "snapshot.json"
	StateName   = "state.json"
)

// ObjectRef describes one stored payload object.
type ObjectRef struct {
	// Name is the logical role, e.g. "repo.bundle", "metadata.tar".
	Name string `json:"name"`
	Key  string `json:"key"`
	// Size and SHA256 describe the stored (sealed) bytes.
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	Codec  string `json:"codec"`
}

// SnapshotDoc is the persisted snapshot document. When the destination is
// encrypted it carries only non-sensitive fields; the manifest is stored in
// an encrypted object referenced by ManifestObject.
type SnapshotDoc struct {
	FormatVersion int    `json:"formatVersion"`
	Format        string `json:"format"`
	ID            string `json:"id"`
	UnitKey       string `json:"unitKey"`
	// Unit is a minimal unit description (no repository details).
	Unit      model.Unit        `json:"unit"`
	Time      time.Time         `json:"time"`
	Tags      map[string]string `json:"tags,omitempty"`
	Encrypted bool              `json:"encrypted"`
	Codec     string            `json:"codec"`
	Size      int64             `json:"size"`

	RetainUntil time.Time `json:"retainUntil,omitzero"`
	Retention   string    `json:"retention,omitempty"`
	LegalHold   bool      `json:"legalHold,omitempty"`

	// Parent is the base snapshot of a differential snapshot (bundle).
	Parent string `json:"parent,omitempty"`
	// Full marks a self-contained snapshot (bundle).
	Full bool `json:"full,omitempty"`
	// Depth counts differentials since the last full (bundle).
	Depth int `json:"depth,omitempty"`

	Objects []ObjectRef `json:"objects"`

	// Manifest is embedded for unencrypted destinations.
	Manifest *model.UnitManifest `json:"manifest,omitempty"`
	// ManifestObject references the encrypted manifest otherwise.
	ManifestObject *ObjectRef `json:"manifestObject,omitempty"`

	Hostname    string `json:"hostname,omitempty"`
	ToolVersion string `json:"toolVersion,omitempty"`

	// KeyID is the keyring identity whose MAC key authenticates the
	// document (encrypted destinations).
	KeyID string `json:"keyId,omitempty"`
	// MAC is hex(HMAC-SHA256) over the document without this field (see
	// DocMAC).
	MAC string `json:"mac,omitempty"`
}

// Object returns the object with the given logical name.
func (d *SnapshotDoc) Object(name string) (ObjectRef, bool) {
	for _, o := range d.Objects {
		if o.Name == name {
			return o, true
		}
	}
	return ObjectRef{}, false
}

// State is the mutable overlay for legal hold / extended retention. It is
// never written with retention so it can always be updated.
type State struct {
	RetainUntil time.Time `json:"retainUntil,omitzero"`
	LegalHold   bool      `json:"legalHold"`
	Updated     time.Time `json:"updated"`
}

// SnapshotPrefix returns "units/<unitKey>/snapshots/<id>/".
func SnapshotPrefix(unitKey, id string) string {
	return UnitsPrefix + unitKey + "/snapshots/" + id + "/"
}

// DocKey returns the snapshot.json key.
func DocKey(unitKey, id string) string { return SnapshotPrefix(unitKey, id) + DocName }

// StateKey returns the state.json key.
func StateKey(unitKey, id string) string { return SnapshotPrefix(unitKey, id) + StateName }

// IndexKey returns the id index key.
func IndexKey(id string) string { return IndexPrefix + id + ".json" }

// LockKey returns the unit writer lease key.
func LockKey(unitKey string) string { return UnitsPrefix + unitKey + "/lock" }

// MinimalUnit strips repository details from a unit.
func MinimalUnit(u model.Unit) model.Unit {
	u.Repo = nil
	return u
}
