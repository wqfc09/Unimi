package transport

import (
	"context"
	"encoding/hex"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/wqfc09/unimi/core/contract/errs"
	"github.com/wqfc09/unimi/core/contract/ids"
)

// SnapshotFetchRequest identifies a logical Snapshot to copy from one Node's
// Storage slot to another. It deliberately contains no host path, secret,
// lease, or provider-native identifier.
type SnapshotFetchRequest struct {
	Workspace  string `json:"workspace"`
	Snapshot   string `json:"snapshot"`
	Revision   string `json:"revision"`
	SourceNode string `json:"source_node"`
	TargetNode string `json:"target_node"`
}

// Validate checks the transport boundary only. Workspace/Snapshot ownership,
// authorization, and source revision freshness remain Core responsibilities.
func (r SnapshotFetchRequest) Validate() error {
	for _, field := range []struct {
		name, value string
	}{
		{"workspace", r.Workspace},
		{"snapshot", r.Snapshot},
		{"revision", r.Revision},
		{"source_node", r.SourceNode},
		{"target_node", r.TargetNode},
	} {
		name, value := field.name, field.value
		if strings.TrimSpace(value) != value {
			return errors.New(name + " must not have surrounding whitespace")
		}
		if value == "" {
			return errors.New(name + " is required")
		}
	}
	for _, field := range []struct {
		name, value string
		kind        ids.Kind
	}{
		{"workspace", r.Workspace, ids.KindWorkspace},
		{"snapshot", r.Snapshot, ids.KindSnapshot},
		{"source_node", r.SourceNode, ids.KindNode},
		{"target_node", r.TargetNode, ids.KindNode},
	} {
		kind, _, err := ids.Parse(field.value)
		if err != nil || kind != field.kind {
			return errors.New(field.name + " has invalid ID format")
		}
	}
	if r.SourceNode == r.TargetNode {
		return errors.New("source and target nodes must differ")
	}
	return nil
}

// SnapshotFetchReceipt is the target Storage slot's opaque observation after
// a fetch. ArtifactRef is meaningful only to the selected provider; it must
// never be interpreted as a host path by Core or Agent.
type SnapshotFetchReceipt struct {
	TransferID   string    `json:"transfer_id,omitempty"`
	Workspace    string    `json:"workspace"`
	Snapshot     string    `json:"snapshot"`
	Revision     string    `json:"revision"`
	SourceNode   string    `json:"source_node"`
	TargetNode   string    `json:"target_node"`
	Provider     string    `json:"provider"`
	ArtifactRef  string    `json:"artifact_ref"`
	SizeBytes    int64     `json:"size_bytes"`
	DigestSHA256 string    `json:"digest_sha256,omitempty"`
	FetchedAt    time.Time `json:"fetched_at"`
}

// SnapshotTransferOffer is the source-side, one-use description of a
// provider transfer. It contains only logical identity and integrity
// metadata; paths, secrets and provider credentials stay on their Nodes.
type SnapshotTransferOffer struct {
	TransferID   string               `json:"transfer_id"`
	Request      SnapshotFetchRequest `json:"request"`
	TransferMode TransferMode         `json:"transfer_mode,omitempty"`
	Provider     string               `json:"provider"`
	SizeBytes    int64                `json:"size_bytes"`
	DigestSHA256 string               `json:"digest_sha256"`
	ExpiresAt    time.Time            `json:"expires_at"`
}

type TransferMode string

const (
	TransferModeArchiveStream    TransferMode = "archive_stream"
	TransferModeResticObjectCopy TransferMode = "restic_object_copy"
)

type SnapshotTransferCapability struct {
	Provider      string         `json:"provider"`
	Modes         []TransferMode `json:"modes"`
	ChunkerParams string         `json:"chunker_params,omitempty"`
}

// ProviderEndpoint is a short-lived, node-local route handle. It deliberately
// carries no repository path, password, OAuth token, or raw restic pack.
// The receiving Node resolves the handle through its own Secret/route store.
type ProviderEndpoint struct {
	Node      string    `json:"node"`
	Provider  string    `json:"provider"`
	Route     string    `json:"route"`
	Handle    string    `json:"handle"`
	ExpiresAt time.Time `json:"expires_at"`
}

func (e ProviderEndpoint) Validate(now time.Time) error {
	if strings.TrimSpace(e.Node) == "" || strings.ContainsAny(e.Node, "/\\\r\n") {
		return errors.New("provider endpoint node is invalid")
	}
	if strings.TrimSpace(e.Provider) == "" || strings.ContainsAny(e.Provider, "/\\\r\n") {
		return errors.New("provider endpoint provider is invalid")
	}
	if strings.TrimSpace(e.Route) == "" || strings.ContainsAny(e.Route, "\r\n") {
		return errors.New("provider endpoint route is invalid")
	}
	if strings.TrimSpace(e.Handle) == "" || strings.ContainsAny(e.Handle, "/\\\r\n") {
		return errors.New("provider endpoint handle is invalid")
	}
	if e.ExpiresAt.IsZero() || !e.ExpiresAt.After(now) {
		return errors.New("provider endpoint is expired")
	}
	return nil
}

// MissingObjectPlan is the provider-neutral delta exchanged between Nodes.
// Object IDs are opaque restic object names, never file paths or pack bytes.
type MissingObjectPlan struct {
	Provider       string   `json:"provider"`
	Snapshot       string   `json:"snapshot"`
	ChunkerParams  string   `json:"chunker_params"`
	ObjectIDs      []string `json:"object_ids"`
	EstimatedBytes int64    `json:"estimated_bytes"`
}

func (p MissingObjectPlan) Validate() error {
	if p.Provider != "restic" || p.Snapshot == "" || p.ChunkerParams == "" {
		return errors.New("restic missing object plan is incomplete")
	}
	if p.EstimatedBytes < 0 || len(p.ObjectIDs) > 100000 {
		return errors.New("restic missing object plan size is invalid")
	}
	for _, id := range p.ObjectIDs {
		if len(id) != 64 || strings.Trim(id, "0123456789abcdefABCDEF") != "" {
			return errors.New("restic object id must be a SHA-256 hex identifier")
		}
	}
	return nil
}

func (c SnapshotTransferCapability) Supports(mode TransferMode) bool {
	for _, candidate := range c.Modes {
		if candidate == mode {
			return true
		}
	}
	return false
}

func SelectTransferMode(source, target SnapshotTransferCapability) (TransferMode, error) {
	if source.Provider == "restic" && target.Provider == "restic" && source.Supports(TransferModeResticObjectCopy) && target.Supports(TransferModeResticObjectCopy) && source.ChunkerParams != "" && source.ChunkerParams == target.ChunkerParams {
		return TransferModeResticObjectCopy, nil
	}
	if source.Supports(TransferModeArchiveStream) && target.Supports(TransferModeArchiveStream) {
		return TransferModeArchiveStream, nil
	}
	return "", errors.New("no compatible snapshot transfer mode")
}

// SnapshotTransferDescription is provider metadata used by Core to issue an
// offer. The provider cannot choose transfer identity or lifetime.
type SnapshotTransferDescription struct {
	Provider     string       `json:"provider"`
	SizeBytes    int64        `json:"size_bytes"`
	DigestSHA256 string       `json:"digest_sha256"`
	TransferMode TransferMode `json:"transfer_mode,omitempty"`
}

func (d SnapshotTransferDescription) Validate() error {
	if strings.TrimSpace(d.Provider) != d.Provider || d.Provider == "" || strings.IndexFunc(d.Provider, unicode.IsSpace) >= 0 {
		return errors.New("provider must be a non-empty opaque identifier")
	}
	if d.SizeBytes < 0 {
		return errors.New("size_bytes cannot be negative")
	}
	if d.TransferMode != "" && d.TransferMode != TransferModeArchiveStream && d.TransferMode != TransferModeResticObjectCopy {
		return errors.New("unsupported transfer mode")
	}
	if len(d.DigestSHA256) != 64 {
		return errors.New("digest_sha256 must be a SHA-256 hex digest")
	}
	if _, err := hex.DecodeString(d.DigestSHA256); err != nil {
		return errors.New("digest_sha256 must be a SHA-256 hex digest")
	}
	return nil
}

func (o SnapshotTransferOffer) Validate(now time.Time) error {
	if err := o.Request.Validate(); err != nil {
		return err
	}
	if !validTransferID(o.TransferID) {
		return errors.New("transfer_id must be an opaque tr_ identifier")
	}
	if err := (SnapshotTransferDescription{Provider: o.Provider, SizeBytes: o.SizeBytes, DigestSHA256: o.DigestSHA256}).Validate(); err != nil {
		return err
	}
	if o.TransferMode != "" && o.TransferMode != TransferModeArchiveStream && o.TransferMode != TransferModeResticObjectCopy {
		return errors.New("unsupported transfer mode")
	}
	if o.ExpiresAt.IsZero() || !o.ExpiresAt.After(now) {
		return errors.New("transfer offer is expired")
	}
	return nil
}

func validTransferID(id string) bool {
	return strings.HasPrefix(id, "tr_") && len(id) > 3 && strings.TrimSpace(id) == id && !strings.ContainsAny(id, "/\\") && strings.IndexFunc(id, unicode.IsSpace) < 0
}

// TransferState is deliberately small. A transfer may be retried while
// pending, but once consumed it cannot be imported a second time.
type TransferState string

const (
	TransferPending  TransferState = "pending"
	TransferStarted  TransferState = "started"
	TransferComplete TransferState = "complete"
	TransferFailed   TransferState = "failed"
)

// TransferFailure is the durable, redacted failure observation for a
// transfer. The data plane may know a provider-specific cause, but Core only
// keeps the stable error projection needed to reconcile a disconnected
// transfer without guessing whether it is safe to retry.
type TransferFailure struct {
	Code       errs.Code       `json:"code"`
	Reason     string          `json:"reason"`
	Retryable  bool            `json:"retryable"`
	SideEffect errs.SideEffect `json:"side_effect"`
}

// TransferStatus is the control-plane status used when a caller reconnects
// and asks what happened to an existing transfer_id.
type TransferStatus struct {
	State   TransferState    `json:"state"`
	Failure *TransferFailure `json:"failure,omitempty"`
}

type transferRecord struct {
	offer   SnapshotTransferOffer
	state   TransferState
	failure *TransferFailure
}

// SnapshotTransferCoordinator is the Core-side idempotency ledger for a
// provider transfer. It tracks the control-plane lifecycle only; bytes are
// still owned by a provider-specific data-plane implementation.
type SnapshotTransferCoordinator struct {
	mu      sync.Mutex
	records map[string]transferRecord
}

// SnapshotTransferSource and SnapshotTransferTarget are the provider seam for
// the future byte channel. The source opens a bounded stream only after Core
// has validated the logical request and issued the offer; the target imports
// it into its own provider-controlled storage. Neither side receives paths,
// repository passwords, leases, or provider credentials through this seam.
type SnapshotTransferSource interface {
	DescribeTransfer(context.Context, SnapshotFetchRequest) (SnapshotTransferDescription, error)
	OpenTransfer(context.Context, SnapshotTransferOffer) (io.ReadCloser, error)
}

type SnapshotTransferTarget interface {
	ImportTransfer(context.Context, SnapshotTransferOffer, io.Reader) (SnapshotFetchReceipt, error)
}

// SnapshotTransferProvider groups both halves for a provider that can serve
// and import the same logical snapshot format. Implementations may expose
// only one half on a Node; the missing half must return an explicit
// unavailable error rather than a successful empty artifact.
type SnapshotTransferProvider interface {
	SnapshotTransferSource
	SnapshotTransferTarget
}

// ResticObjectCopyProvider is an optional optimization for two restic
// locations with matching chunker parameters. It copies provider objects via
// authenticated provider APIs; raw encrypted repository packs and passwords
// never cross the Node boundary.
type ResticObjectCopyProvider interface {
	CopySnapshotObjects(context.Context, SnapshotTransferOffer) (SnapshotFetchReceipt, error)
}

func NewSnapshotTransferCoordinator() *SnapshotTransferCoordinator {
	return &SnapshotTransferCoordinator{records: make(map[string]transferRecord)}
}

// IssueOffer is the only coordinator path that turns provider metadata into
// an offer. This keeps transfer identity, expiry and request binding under
// Core control instead of letting a provider mint its own authorization.
func (c *SnapshotTransferCoordinator) IssueOffer(id string, request SnapshotFetchRequest, description SnapshotTransferDescription, expiresAt, now time.Time) (SnapshotTransferOffer, error) {
	offer := SnapshotTransferOffer{TransferID: id, Request: request, TransferMode: description.TransferMode, Provider: description.Provider, SizeBytes: description.SizeBytes, DigestSHA256: description.DigestSHA256, ExpiresAt: expiresAt}
	if err := c.Create(offer, now); err != nil {
		return SnapshotTransferOffer{}, err
	}
	return offer, nil
}

func (c *SnapshotTransferCoordinator) Create(offer SnapshotTransferOffer, now time.Time) error {
	if c == nil {
		return errors.New("transfer coordinator is required")
	}
	if err := offer.Validate(now); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if existing, ok := c.records[offer.TransferID]; ok {
		if existing.offer != offer {
			return errors.New("transfer_id already belongs to another offer")
		}
		return nil
	}
	c.records[offer.TransferID] = transferRecord{offer: offer, state: TransferPending}
	return nil
}

func (c *SnapshotTransferCoordinator) Start(id string, now time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	record, ok := c.records[id]
	if !ok {
		return errors.New("transfer offer not found")
	}
	if record.state != TransferPending {
		return errors.New("transfer is not pending")
	}
	if !record.offer.ExpiresAt.After(now) {
		record.state = TransferFailed
		failure := TransferFailure{Code: errs.Precondition, Reason: "transfer_offer_expired", SideEffect: errs.SideEffectNone}
		record.failure = transferFailureCopy(&failure)
		c.records[id] = record
		return errors.New("transfer offer is expired")
	}
	record.state = TransferStarted
	record.failure = nil
	c.records[id] = record
	return nil
}

func (c *SnapshotTransferCoordinator) Complete(id string, receipt SnapshotFetchReceipt) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	record, ok := c.records[id]
	if !ok {
		return errors.New("transfer offer not found")
	}
	if record.state != TransferStarted {
		return errors.New("transfer is not started")
	}
	if receipt.TransferID != id {
		return errors.New("receipt transfer_id does not match offer")
	}
	if receipt.Provider != record.offer.Provider {
		return errors.New("receipt provider does not match offer")
	}
	if err := receipt.ValidateFor(record.offer.Request); err != nil {
		return err
	}
	if receipt.DigestSHA256 != record.offer.DigestSHA256 || receipt.SizeBytes != record.offer.SizeBytes {
		return errors.New("receipt integrity metadata does not match offer")
	}
	record.state = TransferComplete
	record.failure = nil
	c.records[id] = record
	return nil
}

func (c *SnapshotTransferCoordinator) Fail(id string) error {
	return c.FailWith(id, TransferFailure{Code: errs.Unavailable, Reason: "transfer_failed", Retryable: true, SideEffect: errs.SideEffectPossible})
}

// FailWith records the public failure projection before returning the
// provider error to the caller. This keeps reconnect/reconcile behavior
// deterministic without persisting secrets or provider-native diagnostics.
func (c *SnapshotTransferCoordinator) FailWith(id string, failure TransferFailure) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	record, ok := c.records[id]
	if !ok {
		return errors.New("transfer offer not found")
	}
	if record.state == TransferComplete {
		return errors.New("completed transfer cannot be failed")
	}
	if err := validateTransferFailure(failure); err != nil {
		return err
	}
	record.state = TransferFailed
	record.failure = transferFailureCopy(&failure)
	c.records[id] = record
	return nil
}

func (c *SnapshotTransferCoordinator) State(id string) (TransferState, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	record, ok := c.records[id]
	if !ok {
		return "", false
	}
	return record.state, true
}

// Status returns the last control-plane observation for id. The returned
// failure is copied so callers cannot mutate the coordinator's ledger.
func (c *SnapshotTransferCoordinator) Status(id string) (TransferStatus, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	record, ok := c.records[id]
	if !ok {
		return TransferStatus{}, false
	}
	return TransferStatus{State: record.state, Failure: transferFailureCopy(record.failure)}, true
}

func validateTransferFailure(failure TransferFailure) error {
	if failure.Code == "" || strings.TrimSpace(failure.Reason) == "" || strings.TrimSpace(failure.Reason) != failure.Reason {
		return errors.New("transfer failure requires code and reason")
	}
	if failure.SideEffect == "" {
		return errors.New("transfer failure requires side_effect")
	}
	if failure.SideEffect != errs.SideEffectNone && failure.SideEffect != errs.SideEffectPossible && failure.SideEffect != errs.SideEffectDone {
		return errors.New("transfer failure side_effect is invalid")
	}
	return nil
}

func transferFailureCopy(failure *TransferFailure) *TransferFailure {
	if failure == nil {
		return nil
	}
	copy := *failure
	return &copy
}

// ValidateFor checks that a receipt belongs to the exact logical request.
// Core still verifies the Workspace/Snapshot registration and source
// revision before calling the fetcher.
func (r SnapshotFetchReceipt) ValidateFor(req SnapshotFetchRequest) error {
	if err := req.Validate(); err != nil {
		return err
	}
	if r.Workspace != req.Workspace || r.Snapshot != req.Snapshot || r.Revision != req.Revision || r.SourceNode != req.SourceNode || r.TargetNode != req.TargetNode {
		return errors.New("snapshot fetch receipt does not match request")
	}
	if strings.TrimSpace(r.Provider) == "" || strings.TrimSpace(r.ArtifactRef) == "" {
		return errors.New("snapshot fetch receipt requires provider and artifact_ref")
	}
	if err := validateOpaqueArtifactRef(r.ArtifactRef); err != nil {
		return err
	}
	if r.SizeBytes < 0 {
		return errors.New("snapshot fetch receipt size cannot be negative")
	}
	if r.FetchedAt.IsZero() {
		return errors.New("snapshot fetch receipt requires fetched_at")
	}
	return nil
}

func validateOpaqueArtifactRef(ref string) error {
	if strings.TrimSpace(ref) != ref || strings.IndexFunc(ref, unicode.IsSpace) >= 0 {
		return errors.New("artifact_ref must not contain whitespace")
	}
	if filepath.IsAbs(ref) || strings.HasPrefix(ref, "/") || strings.HasPrefix(ref, `\`) || (len(ref) >= 2 && ref[1] == ':') {
		return errors.New("artifact_ref must be opaque and relative")
	}
	if strings.ContainsAny(ref, `/\\`) || strings.Contains(ref, "..") {
		return errors.New("artifact_ref must not contain path separators or parent traversal")
	}
	lower := strings.ToLower(ref)
	if strings.HasPrefix(lower, "secret") || strings.HasPrefix(lower, "lease") {
		return errors.New("artifact_ref must not contain secret or lease references")
	}
	return nil
}

// SnapshotFetcher is the application seam for a trusted Node-to-Node fetch.
// Implementations own only bytes and provider-native storage; Core remains
// responsible for identity, authorization, version checks, and Replica lease.
type SnapshotFetcher interface {
	FetchSnapshot(context.Context, SnapshotFetchRequest) (SnapshotFetchReceipt, error)
}

// SnapshotFetchProducer is the source-side half of the trusted node channel.
// The implementation owns provider-specific transfer coordination and returns
// only the target Storage's opaque receipt; it must not expose host paths,
// secrets, leases, or provider-native credentials through this contract.
type SnapshotFetchProducer interface {
	FetchSnapshot(context.Context, SnapshotFetchRequest) (SnapshotFetchReceipt, error)
}
