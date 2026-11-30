package record

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/juntwang/rhoai-nightly-updater/pkg/cluster/internal/kube"
)

// Pending creates: an object this tool is about to create is remembered
// before it exists, so a create that cannot be recorded afterwards is never
// left as nobody's.
//
// Every create path makes an object with the tool's label and then records
// its UID in the snapshot ConfigMap: the UID is what makes the object this
// tool's (a label alone is no evidence, anyone who may create the object
// can set it). CreateTracked puts a step before the create and one into
// the record write:
//
//  1. It writes a pending entry (snapshot key PendingCreatesKey) naming the
//     object (part, kind, project, name), who creates it and a random
//     128-bit nonce. A user's entry is admitted by the caps of users'
//     records here, counted as the entry it becomes, so the record write
//     after the create is never refused as full. A second pending entry
//     for the same object is refused while one is unresolved.
//  2. It creates the object with the annotation CreateIDAnnotation set to
//     the nonce.
//  3. In one UpdateSnapshot change it records the object (the feature's
//     own entry, its existing schema) and removes the pending entry: two
//     applies, the second conditional on the first, not one atomic write.
//
// When that change fails, the record is read again (PendingKind.RecordedUID):
// an object whose UID it holds (the first apply went through) is this
// tool's, and its pending entry stays for the next resolution to remove; a
// record that does not hold it has the object deleted again by UID, as
// before; a record that cannot be read keeps the object and the entry.
// When the delete fails too, or the create itself failed, the object is
// read by kind and name: an object whose create-id is the entry's nonce,
// made within the create's time window, is adopted (recorded with its UID,
// as made by the entry's creator); another object of that name is someone
// else's, left alone, and the entry is dropped; a failed read keeps the
// entry. A 404 drops it only when the create cannot store the object any
// more: it was refused outright (a 4xx), it went through, or the server's
// limit for it (kube.CreateTimeout, sent with it) and a margin passed
// since it started (PendingCreateBound); a timed-out create or a 5xx may
// still be stored after its answer. An entry is never dropped without
// that observation. ResolvePending does the same at the start of the part's
// Set up, Delete and Clean up, under the operation's lock: it adopts or
// drops, never deletes; deletion goes through the part's own recorded-UID
// path on the user's token. Status reads only show a neutral line
// (PendingNote).
//
// The nonce is written only to this ConfigMap, to the object's annotation
// and, for a project recipe step's create, to that run's record in the
// operation ConfigMap (WithCreateID): never logged, never returned by an
// API. Someone who may read the object can read the annotation; one who
// may also delete it and make another of the same kind and name could
// copy it onto theirs, which this tool would then adopt and manage as its
// own: only their own object, in a project where they could already
// change it (SECURITY.md).
const (
	PendingCreatesKey     = "pendingCreates"
	pendingCreatesManager = "rhoai-nightly-updater-pending-creates"
	// CreateIDAnnotation carries a pending entry's nonce on the object it
	// creates.
	CreateIDAnnotation = "rhoai-nightly-updater/create-id"
)

// PendingCreate is one pending entry: an object this tool is creating, or
// created and could not record yet.
type PendingCreate struct {
	// Part is the feature whose object it is ("workbench", "kueue",
	// "models", "projectStorage"); Kind its API kind. Project is its
	// namespace ("" for a cluster-scoped object); ProjectUID the
	// namespace's UID for a user's entry.
	Part       string `json:"part"`
	Kind       string `json:"kind"`
	Project    string `json:"project,omitempty"`
	ProjectUID string `json:"projectUID,omitempty"`
	Name       string `json:"name"`
	By         string `json:"by,omitempty"`
	ActorRole  string `json:"actorRole,omitempty"`
	StartedAt  string `json:"startedAt"`
	Nonce      string `json:"nonce"`
	// RecordKey and RecordEntry are the feature's entry the object is
	// recorded in (the caps of users' records count the pending entry as
	// that entry).
	RecordKey   string `json:"recordKey,omitempty"`
	RecordEntry string `json:"recordEntry,omitempty"`
	// Within is what the part's record must still be about for the object
	// to be adopted into it (a record of one setup on the cluster, such as
	// the distributed workloads': its project and namespace UID); "" when
	// the record is keyed by the object's own project.
	Within string `json:"within,omitempty"`
}

// Owner is who an entry records as having made its object: the pending
// entry's creator for an adopted object, not who resolved it.
type Owner struct {
	By, ActorRole, ProjectUID, At string
}

// Owner is who made e's object.
func (e PendingCreate) Owner() Owner {
	return Owner{By: e.By, ActorRole: e.ActorRole, ProjectUID: e.ProjectUID, At: e.StartedAt}
}

// OwnerOf is c's actor, recording now.
func OwnerOf(c *kube.Client) Owner {
	if o, ok := actingAs(c); ok {
		return o
	}
	return Owner{By: kube.GetUser(c), ActorRole: ActorRole(c), ProjectUID: c.ProjectUID(), At: kube.NowRFC3339()}
}

// actorKey marks the UpdateSnapshot change that records a pending entry's
// object: the caps of users' records admit it as its creator's
// (AdmitUserEntryNamed), whoever resolves it.
type actorKey struct{}

func actingAs(c *kube.Client) (Owner, bool) {
	if c == nil || c.Context() == nil {
		return Owner{}, false
	}
	o, ok := c.Context().Value(actorKey{}).(Owner)
	return o, ok
}

// ErrNotAdoptable is a PendingKind.Record's refusal of an object whose
// record is about something else now (another project, or the same name
// made again: another namespace UID): the object is left alone and its
// entry dropped.
var ErrNotAdoptable = errors.New("the record is about another setup now")

// PendingCreateBound is how long after its start a create may still store
// its object: the limit the server enforces for it (kube.CreateTimeout)
// plus a margin for the clocks and the request's way there.
const PendingCreateBound = kube.CreateTimeout + time.Minute

// creationMargin is how much earlier than its pending entry's start an
// adopted object may have been made (the API server's clock against this
// pod's).
const creationMargin = time.Minute

// slot is the entry's key in PendingCreatesKey: one per object.
func (e PendingCreate) slot() string { return pendingSlot(e.Part, e.Kind, e.Project, e.Name) }

func pendingSlot(part, kind, project, name string) string {
	return project + "/" + part + "/" + kind + "/" + name
}

// PendingKind is how a part reads and records one kind of its objects:
// what CreateTracked and ResolvePending need from it, no more.
type PendingKind struct {
	Part, Kind string
	// RecordKey is the snapshot key the part records the object in.
	RecordKey string
	// Read reads the object by its project and name with c (found false
	// on a 404). Any error keeps a pending entry.
	Read func(c *kube.Client, project, name string) (kube.ObjectMeta, bool, error)
	// Record records meta (the object as created or read) as this tool's,
	// made by e.Owner(), with tc, inside the UpdateSnapshot change that also
	// removes the pending entry (an UpdateSnapshot inside it joins that
	// change). ErrNotAdoptable refuses an object the record is no longer
	// about.
	Record func(tc *kube.Client, e PendingCreate, meta kube.ObjectMeta) error
	// RecordedUID reads, afresh, the UID the part's record holds for the
	// object of project and name ("" for none).
	RecordedUID func(c *kube.Client, project, name string) (string, error)
}

// TrackedCreate is one create through CreateTracked.
type TrackedCreate struct {
	Kind PendingKind
	// Project and Name are the object's; Entry the name of the part's
	// entry it is recorded in (for the caps); Within as in PendingCreate.
	Project, Name, Entry, Within string
	// Object is the manifest; CreateTracked sends a copy with
	// CreateIDAnnotation.
	Object map[string]any
	// Create sends obj and returns what the API server answered. created
	// is false when the part found the object there and changed it
	// instead (it was recorded already): nothing is recorded then.
	Create func(obj map[string]any) (meta kube.ObjectMeta, created bool, err error)
	// Undo deletes the created object again by its UID.
	Undo func(uid string) error
	// After runs a step that follows the create (the record write, the
	// pending entry's removal, the read of the object) with the client it
	// gives fn: the part's post-operation context. nil: c.
	After func(fn func(c *kube.Client) error) error
}

// TrackedOutcome is how a CreateTracked ended.
type TrackedOutcome int

const (
	// TrackedRecorded: the object was created (or, after an ambiguous
	// create, found with the nonce) and is recorded as this tool's.
	TrackedRecorded TrackedOutcome = iota
	// TrackedChanged: the part changed an object that was there already.
	TrackedChanged
	// TrackedNotStarted: the pending entry could not be written (Err), so
	// nothing was sent.
	TrackedNotStarted
	// TrackedCreateFailed: the create failed (Err). Kept: its object could
	// not be read afterwards, and the pending entry stays.
	TrackedCreateFailed
	// TrackedUndone: the object could not be recorded (Err) and was deleted
	// again (or is gone).
	TrackedUndone
	// TrackedKept: the object could neither be recorded (Err) nor deleted
	// again (UndoErr); the pending entry stays and a later Set up, Delete
	// or Clean up adopts it (NotRecordedNorUndone says so).
	TrackedKept
)

// TrackedResult is the result of CreateTracked.
type TrackedResult struct {
	Outcome TrackedOutcome
	// Meta is the object's metadata (TrackedRecorded, TrackedChanged).
	Meta         kube.ObjectMeta
	Err, UndoErr error
	Kept         bool
}

// PendingSlotError refuses a create whose object has an unresolved pending
// entry (its earlier create could not be resolved yet).
type PendingSlotError struct{ Msg string }

func (e *PendingSlotError) Error() string { return e.Msg }

// ErrorCodePendingCreate is the errorCode of a PendingSlotError.
const ErrorCodePendingCreate = "pending_create"

// ErrorSentence is ErrorText as a sentence (with its final period).
func ErrorSentence(c *kube.Client, err error) string {
	text := ErrorText(c, err)
	if strings.HasSuffix(text, ".") {
		return text
	}
	return text + "."
}

// PendingKeptNote follows the message of a failed create whose pending
// entry stays (TrackedResult.Kept): whether the create made the object
// could not be read.
const PendingKeptNote = " Whether the create made it cannot be read now: this tool remembers the create, and the next Set up, Delete or Clean up of this part records the object as this tool's if it was made."

// A project recipe step plans the nonce of its part's create before the
// step runs, and records it in the run's record first, so a run that ends
// at any point after the create (a crash included) can still tell the
// object it made (WithCreateID). The planned nonce is a NewCreateID.

type plannedCreateIDKey struct{}

type plannedCreateID struct{ part, kind, nonce string }

// NewCreateID is a new create-id nonce, as CreateTracked makes one.
func NewCreateID() (string, error) { return newNonce() }

// WithCreateID is ctx whose create of an object of part and kind through
// CreateTracked uses nonce (a NewCreateID) as its create-id, instead of a
// new one. Other creates are unchanged.
func WithCreateID(ctx context.Context, part, kind, nonce string) context.Context {
	return context.WithValue(ctx, plannedCreateIDKey{}, plannedCreateID{part: part, kind: kind, nonce: nonce})
}

// plannedNonce is the nonce c's context planned for a create of part and
// kind ("" for none, or one that is not a nonce).
func plannedNonce(c *kube.Client, part, kind string) string {
	if c == nil || c.Context() == nil {
		return ""
	}
	p, ok := c.Context().Value(plannedCreateIDKey{}).(plannedCreateID)
	if !ok || p.part != part || p.kind != kind || !nonceShape.MatchString(p.nonce) {
		return ""
	}
	return p.nonce
}

// nonceShape is a newNonce: 128 bits in lowercase hex.
var nonceShape = regexp.MustCompile(`^[0-9a-f]{32}$`)

// CarriesCreateID reports whether meta's create-id annotation is nonce (a
// create's, as WithCreateID planned it): the object is the one that create
// made. Never for an empty nonce.
func CarriesCreateID(meta kube.ObjectMeta, nonce string) bool { return carriesNonce(meta, nonce) }

// newNonce is a pending entry's nonce: 128 random bits.
var newNonce = func() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// CreateTracked creates t's object as described at the top of this file.
// The pending entry is written with c, the create runs as t.Create does,
// and every step after it through t.After.
func CreateTracked(c *kube.Client, t TrackedCreate) TrackedResult {
	after := t.After
	if after == nil {
		after = func(fn func(*kube.Client) error) error { return fn(c) }
	}
	nonce, err := newNonce()
	if planned := plannedNonce(c, t.Kind.Part, t.Kind.Kind); planned != "" {
		nonce, err = planned, nil
	}
	if err != nil {
		return TrackedResult{Outcome: TrackedNotStarted, Err: fmt.Errorf("make the create's nonce: %w", err)}
	}
	e := PendingCreate{Part: t.Kind.Part, Kind: t.Kind.Kind, Project: t.Project, ProjectUID: c.ProjectUID(), Name: t.Name,
		By: kube.GetUser(c), ActorRole: ActorRole(c), StartedAt: kube.Clock().Now().UTC().Format(time.RFC3339), Nonce: nonce, RecordKey: t.Kind.RecordKey, RecordEntry: t.Entry, Within: t.Within}
	if err := writePending(c, e); err != nil {
		return TrackedResult{Outcome: TrackedNotStarted, Err: err}
	}
	meta, created, err := t.Create(withCreateID(t.Object, nonce))
	if err != nil {
		// A refused create stored nothing; one that timed out or failed
		// on the server may still store the object after its answer.
		res := resolveAfter(after, t.Kind, e, !createUncertain(err))
		if res.adopted {
			return TrackedResult{Outcome: TrackedRecorded, Meta: res.meta}
		}
		return TrackedResult{Outcome: TrackedCreateFailed, Err: err, Kept: res.kept}
	}
	if !created {
		// The part changed an object that was there (and recorded): this
		// create made nothing.
		if err := after(func(ac *kube.Client) error { return dropPending(ac, e) }); err != nil {
			logPendingStays("the pending entry of an object that was there already cannot be removed", e, err)
		}
		return TrackedResult{Outcome: TrackedChanged, Meta: meta}
	}
	recErr := after(func(ac *kube.Client) error { return finalizePending(ac, t.Kind, e, meta) })
	if recErr == nil {
		return TrackedResult{Outcome: TrackedRecorded, Meta: meta}
	}
	// The change may have recorded the object before it failed (its first
	// apply): a fresh read of the record tells, before anything is undone.
	var recorded string
	readErr := after(func(ac *kube.Client) error {
		uid, err := t.Kind.RecordedUID(ac, e.Project, e.Name)
		recorded = uid
		return err
	})
	switch {
	case readErr != nil:
		logPendingStays("whether a created object was recorded cannot be read", e, readErr)
		return TrackedResult{Outcome: TrackedKept, Err: recErr, UndoErr: readErr, Kept: true}
	case recorded != "" && recorded == meta.UID:
		// Recorded: the entry stays until the next resolution adopts the
		// object again (the same UID) and removes it.
		return TrackedResult{Outcome: TrackedRecorded, Meta: meta}
	}
	undoErr := t.Undo(meta.UID)
	if undoErr == nil || kube.IsK8sNotFound(undoErr) {
		// Deleted again (by UID): what was made is going.
		if err := after(func(ac *kube.Client) error { return dropPending(ac, e) }); err != nil {
			logPendingStays("the pending entry of an object deleted again cannot be removed", e, err)
		}
		return TrackedResult{Outcome: TrackedUndone, Err: recErr}
	}
	res := resolveAfter(after, t.Kind, e, true)
	switch {
	case res.adopted:
		return TrackedResult{Outcome: TrackedRecorded, Meta: res.meta}
	case res.dropped:
		return TrackedResult{Outcome: TrackedUndone, Err: recErr}
	}
	return TrackedResult{Outcome: TrackedKept, Err: recErr, UndoErr: undoErr, Kept: true}
}

// createUncertain reports whether a create that failed with err may still
// store its object: a 5xx (a timeout included) or 408 from the server, or
// no answer at all. A 4xx refusal (validation, admission, a name taken, a
// namespace that is not there) stored nothing.
func createUncertain(err error) bool {
	var k8s *kube.K8sError
	if errors.As(err, &k8s) {
		return k8s.Status >= 500 || k8s.Status == http.StatusRequestTimeout
	}
	return true
}

// withCreateID is a copy of obj whose metadata.annotations carry nonce.
func withCreateID(obj map[string]any, nonce string) map[string]any {
	out := maps.Clone(obj)
	meta := map[string]any{}
	if m, ok := obj["metadata"].(map[string]any); ok {
		meta = maps.Clone(m)
	}
	ann := map[string]any{}
	switch a := meta["annotations"].(type) {
	case map[string]any:
		ann = maps.Clone(a)
	case map[string]string:
		for k, v := range a {
			ann[k] = v
		}
	}
	ann[CreateIDAnnotation] = nonce
	meta["annotations"] = ann
	out["metadata"] = meta
	return out
}

// resolution is what resolveOne observed and did.
type resolution struct {
	adopted, dropped, kept bool
	meta                   kube.ObjectMeta
}

func resolveAfter(after func(func(*kube.Client) error) error, kind PendingKind, e PendingCreate, settled bool) resolution {
	res := resolution{kept: true}
	_ = after(func(ac *kube.Client) error {
		res = resolveOne(ac, kind, e, settled)
		return nil
	})
	return res
}

// resolveOne reads e's object and adopts it (its create-id is e's nonce
// and it was made in the create's window), or drops e (another object of
// that name; or none, once the create cannot store one any more: settled,
// or PendingCreateBound passed since it started); a failed read, adopt or
// drop keeps e. It never deletes anything.
func resolveOne(c *kube.Client, kind PendingKind, e PendingCreate, settled bool) resolution {
	// Whether the create can still store its object is decided before the
	// read: a 404 drops the entry only when the read began after the
	// create's bound (a read from before it may predate a late commit).
	over := settled || boundPassed(e)
	meta, found, err := kind.Read(c, e.Project, e.Name)
	if err != nil {
		logPendingStays("the object of a pending create cannot be read", e, err)
		return resolution{kept: true}
	}
	if !found && !over {
		// The create may still store it.
		return resolution{kept: true}
	}
	if found && carriesNonce(meta, e.Nonce) && madeInWindow(meta, e) {
		err := finalizePending(c, kind, e, meta)
		if err == nil {
			slog.Info("adopted the object of a pending create", "part", e.Part, "kind", e.Kind, "project", e.Project, "name", e.Name)
			return resolution{adopted: true, meta: meta}
		}
		if !errors.Is(err, ErrNotAdoptable) {
			logPendingStays("the object of a pending create cannot be recorded", e, err)
			return resolution{kept: true}
		}
		slog.Info("dropped a pending create: the part's record is about another setup now", "part", e.Part, "kind", e.Kind, "project", e.Project, "name", e.Name)
	}
	// Gone, or another object of that name (no nonce, another one, made
	// outside the create's window, or one the record is no longer about):
	// left alone.
	if err := dropPending(c, e); err != nil {
		logPendingStays("the pending entry of an object that is gone or not this tool's cannot be removed", e, err)
		return resolution{kept: true}
	}
	if found {
		slog.Info("dropped a pending create: the object of that name is not the one it made", "part", e.Part, "kind", e.Kind, "project", e.Project, "name", e.Name)
	}
	return resolution{dropped: true, meta: meta}
}

// boundPassed reports whether e's create can no longer store its object
// (PendingCreateBound since it started; an unreadable start: not yet).
func boundPassed(e PendingCreate) bool {
	start, err := time.Parse(time.RFC3339, e.StartedAt)
	return err == nil && kube.Clock().Now().After(start.Add(PendingCreateBound))
}

// madeInWindow reports whether meta was made while e's create could store
// it: from creationMargin before its start to PendingCreateBound after.
// An object made earlier or later is another, even with the nonce (copied
// from the annotation by someone who can read it).
func madeInWindow(meta kube.ObjectMeta, e PendingCreate) bool {
	start, err := time.Parse(time.RFC3339, e.StartedAt)
	if err != nil {
		return false
	}
	made, err := time.Parse(time.RFC3339, meta.CreationTimestamp)
	if err != nil {
		return false
	}
	return !made.Before(start.Add(-creationMargin)) && !made.After(start.Add(PendingCreateBound))
}

// Adoptable reports whether meta is the object e's create made, by the
// rule a resolution adopts it by (resolveOne): its create-id is e's nonce
// and it was made in the create's window.
func Adoptable(meta kube.ObjectMeta, e PendingCreate) bool {
	return carriesNonce(meta, e.Nonce) && madeInWindow(meta, e)
}

// MayStillStore reports whether e's create may still store its object
// (PendingCreateBound has not passed since it started): a resolution keeps
// e while its object is not there.
func MayStillStore(e PendingCreate) bool { return !boundPassed(e) }

// carriesNonce reports whether meta's create-id is nonce (never for an
// empty one).
func carriesNonce(meta kube.ObjectMeta, nonce string) bool {
	got, ok := meta.Annotations[CreateIDAnnotation]
	return ok && nonce != "" && subtle.ConstantTimeCompare([]byte(got), []byte(nonce)) == 1
}

// logPendingStays logs why e stays, by the error's HTTP status or category
// only; never the nonce.
func logPendingStays(msg string, e PendingCreate, err error) {
	kube.LogFactReadFailure(msg, "pending create", err, "part", e.Part, "kind", e.Kind, "project", e.Project, "name", e.Name)
}

// ResolvePending resolves the pending entries of kinds (in project; ""
// for every project) as resolveOne does, with c: at the start of the
// part's Set up, Delete and Clean up, under the operation's lock. An entry
// that cannot be resolved stays (logged); a failed read of the entries is
// logged, and the part's own steps go on (a create of that object is
// refused while its entry stays).
func ResolvePending(c *kube.Client, project string, kinds ...PendingKind) {
	if PendingResolutionSkipped(c) {
		return
	}
	resolvePendingOf(c, project, nil, kinds...)
}

type skipResolutionKey struct{}

// WithoutPendingResolution is ctx whose actions leave the pending creates
// to their caller (ResolvePending does nothing): a project recipe's Clean
// up resolved its own run's before it began, and its removals must not
// adopt or drop another run's.
func WithoutPendingResolution(ctx context.Context) context.Context {
	return context.WithValue(ctx, skipResolutionKey{}, true)
}

// PendingResolutionSkipped reports whether c's context is
// WithoutPendingResolution.
func PendingResolutionSkipped(c *kube.Client) bool {
	if c == nil || c.Context() == nil {
		return false
	}
	skip, _ := c.Context().Value(skipResolutionKey{}).(bool)
	return skip
}

// ResolvePendingOf is ResolvePending of only the entries whose nonce is
// one of nonces (a project recipe run's create-ids: its Clean up resolves
// what that run may have made, never another run's or another user's
// pending creates). No nonce: nothing.
func ResolvePendingOf(c *kube.Client, project string, nonces []string, kinds ...PendingKind) {
	if len(nonces) > 0 {
		resolvePendingOf(c, project, nonces, kinds...)
	}
}

// resolvePendingOf resolves the entries of kinds in project, only those
// whose nonce is one of nonces when it is not nil.
func resolvePendingOf(c *kube.Client, project string, nonces []string, kinds ...PendingKind) {
	pending, err := ReadPendingCreates(c)
	if err != nil {
		kube.LogFactReadFailure("cannot read this tool's pending creates", "snapshot", err)
		return
	}
	for _, slot := range slices.Sorted(maps.Keys(pending)) {
		e := pending[slot]
		if project != "" && e.Project != project || nonces != nil && !slices.Contains(nonces, e.Nonce) {
			continue
		}
		i := slices.IndexFunc(kinds, func(k PendingKind) bool { return k.Part == e.Part && k.Kind == e.Kind })
		if i < 0 {
			continue
		}
		resolveOne(c, kinds[i], e, false)
	}
}

// PendingNote is the neutral line a status shows when objects of part (in
// the projects in accepts; nil: every one) have pending entries, "" when
// none do or they cannot be read. It names no object and writes nothing.
func PendingNote(c *kube.Client, part string, in func(project string) bool) string {
	pending, err := ReadPendingCreates(c)
	if err != nil {
		return ""
	}
	n := 0
	for _, e := range pending {
		if e.Part == part && (in == nil || in(e.Project)) {
			n++
		}
	}
	if n == 0 {
		return ""
	}
	return fmt.Sprintf("%d %s this tool created %s not recorded yet (pending). The next Set up, Delete or Clean up of this part records %s as this tool's, or forgets %s if %s gone.",
		n, kube.Verb(n, "object", "objects"), kube.Verb(n, "is", "are"), kube.Verb(n, "it", "them"), kube.Verb(n, "it", "them"), kube.Verb(n, "it is", "they are"))
}

// ReadPendingCreates reads the pending entries by slot (none when the
// ConfigMap or the key is missing).
func ReadPendingCreates(c *kube.Client) (map[string]PendingCreate, error) {
	raw, err := ReadSnapshotKey(c, PendingCreatesKey)
	if err != nil {
		return nil, fmt.Errorf("read this tool's pending creates: %w", err)
	}
	out := map[string]PendingCreate{}
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			return nil, fmt.Errorf("parse this tool's pending creates: %w", err)
		}
	}
	return out, nil
}

func writePendingCreates(c *kube.Client, pending map[string]PendingCreate) error {
	data, err := json.Marshal(pending)
	if err != nil {
		return err
	}
	if err := WriteSnapshotKey(c, PendingCreatesKey, pendingCreatesManager, string(data)); err != nil {
		return fmt.Errorf("record this tool's pending creates: %w", err)
	}
	return nil
}

// writePending adds e, refused while an entry for its object stays and,
// for a user's, by the caps of users' records (admitPending), in one
// change.
func writePending(c *kube.Client, e PendingCreate) error {
	return UpdateSnapshot(c, func(tc *kube.Client) error {
		pending, err := ReadPendingCreates(tc)
		if err != nil {
			return err
		}
		if _, has := pending[e.slot()]; has {
			return &PendingSlotError{Msg: fmt.Sprintf("An earlier create of %s %s by this tool is not resolved yet: whether it made the object cannot be read now. Set up again later: it then records the object as this tool's or forgets the earlier create.", e.Kind, e.Name)}
		}
		data, err := json.Marshal(e)
		if err != nil {
			return err
		}
		if e.ActorRole == ActorRoleUser {
			if err := admitPending(tc, e, data); err != nil {
				return err
			}
		}
		pending[e.slot()] = e
		return writePendingCreates(tc, pending)
	})
}

// dropPending removes e (its slot, with its nonce) in one change.
func dropPending(c *kube.Client, e PendingCreate) error {
	return UpdateSnapshot(c, func(tc *kube.Client) error { return removePendingIn(tc, e) })
}

func removePendingIn(tc *kube.Client, e PendingCreate) error {
	pending, err := ReadPendingCreates(tc)
	if err != nil {
		return err
	}
	cur, has := pending[e.slot()]
	if !has || cur.Nonce != e.Nonce {
		return nil
	}
	delete(pending, e.slot())
	return writePendingCreates(tc, pending)
}

// finalizingKey marks the UpdateSnapshot change that records the object of
// a pending entry (its slot): the caps then count that entry as the one
// recorded (AdmitUserEntryNamed).
type finalizingKey struct{}

func finalizingSlot(c *kube.Client) string {
	if c == nil || c.Context() == nil {
		return ""
	}
	s, _ := c.Context().Value(finalizingKey{}).(string)
	return s
}

// finalizePending records meta (kind.Record, as made by e's creator) and
// removes e in one UpdateSnapshot change.
func finalizePending(c *kube.Client, kind PendingKind, e PendingCreate, meta kube.ObjectMeta) error {
	return UpdateSnapshot(c, func(tc *kube.Client) error {
		ctx := context.WithValue(tc.Context(), finalizingKey{}, e.slot())
		fc := tc.WithContext(context.WithValue(ctx, actorKey{}, e.Owner()))
		if err := kind.Record(fc, e, meta); err != nil {
			return err
		}
		return removePendingIn(fc, e)
	})
}

// admitPending admits a user's pending entry e (JSON data) by the caps of
// users' records, counted as the entry it becomes, so recording its object
// later is never refused as full: its bytes with room for the largest entry
// of its class (the record write replaces it), one entry of its class when
// it adds one, and its project for the projects caps.
func admitPending(c *kube.Client, e PendingCreate, data []byte) error {
	ceiling, class := ceilingOf(e.RecordKey)
	owners, err := ReadRecordOwners(c)
	if err != nil {
		kube.LogFactReadFailure("cannot read this tool's records for the users' caps", "snapshot", err)
		return fmt.Errorf("cannot read this tool's records (%s)", kube.FactReadProblem(err))
	}
	size := entryBytes(e.slot(), data) + ceiling.bytes
	var prior *RecordOwner
	for i, o := range owners {
		// The entry it becomes replaces the same entry's old value: the
		// reserve above holds its largest size.
		same := slices.Contains(class, o.Key) && (o.Key == e.RecordKey || e.RecordKey == "") && o.Name == e.RecordEntry
		if same {
			prior = &owners[i]
		}
		if o.ActorRole == ActorRoleUser && !same {
			size += o.Bytes
		}
	}
	if size > MaxUserRecordBytes {
		return recordBytesFull(size)
	}
	if prior == nil || prior.ActorRole != ActorRoleUser {
		if n := classEntries(owners, class, e.RecordEntry); n >= ceiling.entries {
			return recordEntriesFull(n)
		}
	}
	entry := RecordOwner{Project: e.Project, ProjectUID: e.ProjectUID, By: e.By, ActorRole: ActorRoleUser}
	msg, err := UserRecordCapRefusal(owners, entry, func(o RecordOwner) (bool, error) { return ProjectExists(c, o) })
	if err != nil {
		kube.LogFactReadFailure("cannot read whether a recorded project exists", "Namespace", err)
		return fmt.Errorf("cannot check this tool's records (%s)", kube.FactReadProblem(err))
	}
	if msg != "" {
		return &RecordsFullError{Msg: msg}
	}
	return nil
}

// classEntries counts users' entries of class, and users' pending entries
// that add one (their entry is not recorded yet), but not one that adds
// except: the entry about to be added.
func classEntries(owners []RecordOwner, class []string, except string) int {
	recorded := map[string]bool{}
	n := 0
	for _, o := range owners {
		if o.ActorRole == ActorRoleUser && slices.Contains(class, o.Key) {
			recorded[o.Key+"\x00"+o.Name] = true
			n++
		}
	}
	adds := map[string]bool{}
	for _, o := range owners {
		if o.ActorRole != ActorRoleUser || o.Key != PendingCreatesKey {
			continue
		}
		_, of := ceilingOf(o.pendingKey)
		k := kube.FirstNonEmpty(o.pendingKey, of[0]) + "\x00" + o.pendingEntry
		if slices.Equal(of, class) && !recorded[k] && o.pendingEntry != except && !adds[k] {
			adds[k] = true
			n++
		}
	}
	return n
}

// pendingOwners are the users' pending entries as RecordOwners: by their
// project and who creates the object, with the bytes the entry takes and
// room for the largest entry of its class.
func pendingOwners(raw string) ([]RecordOwner, error) {
	entries := map[string]json.RawMessage{}
	if err := json.Unmarshal([]byte(raw), &entries); err != nil {
		return nil, fmt.Errorf("parse this tool's records (%s): %w", PendingCreatesKey, err)
	}
	var out []RecordOwner
	for k, v := range entries {
		var e PendingCreate
		if err := json.Unmarshal(v, &e); err != nil {
			return nil, fmt.Errorf("parse this tool's records (%s): %w", PendingCreatesKey, err)
		}
		ceiling, _ := ceilingOf(e.RecordKey)
		out = append(out, RecordOwner{Key: PendingCreatesKey, Name: k, Project: e.Project, ProjectUID: e.ProjectUID, By: e.By, ActorRole: e.ActorRole,
			Bytes: entryBytes(k, v) + ceiling.bytes, pendingKey: e.RecordKey, pendingEntry: e.RecordEntry})
	}
	return out, nil
}

// ForgetGonePendingCreates drops the pending entries whose namespace is
// gone (gone answers for a project's name and the namespace UID the entry
// recorded, "" for none: a namespace made again under the name is another
// one, and the old one's objects went with it; a cluster-scoped object's
// entry has no project and stays), in one change, and returns their slots.
func ForgetGonePendingCreates(c *kube.Client, gone func(project, projectUID string) bool) ([]string, error) {
	var dropped []string
	err := UpdateSnapshot(c, func(tc *kube.Client) error {
		dropped = nil
		pending, err := ReadPendingCreates(tc)
		if err != nil {
			return err
		}
		for slot, e := range pending {
			if e.Project != "" && gone(e.Project, e.ProjectUID) {
				delete(pending, slot)
				dropped = append(dropped, slot)
			}
		}
		if len(dropped) == 0 {
			return nil
		}
		return writePendingCreates(tc, pending)
	})
	if err != nil {
		return nil, err
	}
	slices.Sort(dropped)
	return dropped, nil
}
