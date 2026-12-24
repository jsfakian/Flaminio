package domain

import (
	"errors"
	"fmt"
	"math"
	"unicode"
	"unicode/utf8"
)

// NodeStateSchema is the version of the node state, rebuild policy and rebuild clock records.
const NodeStateSchema uint8 = 1

// Node states (docs/issues/45). A state says where replicas should be, never which data is good.
const (
	NodeActive  = "active"
	NodeMissing = "missing"
	NodeFailed  = "failed"
)

const (
	MaxStateReasonBytes = 256
	// MaxStateActorBytes fits a SPIFFE id with the longest trust domain and names.
	MaxStateActorBytes = 768
	// MaxNodeStateRecordBytes fits the longest reason and actor, every byte escaped.
	MaxNodeStateRecordBytes     = 8192
	MaxRebuildPolicyRecordBytes = 256
	MaxRebuildClockRecordBytes  = 256

	MinRebuildWaitSeconds     uint32 = 1
	MaxRebuildWaitSeconds     uint32 = 86400
	DefaultRebuildWaitSeconds uint32 = 600
)

// NodeStateRecord is a data node's stored state. Times are the writer's wall clock, for people to
// read: only the rebuild clock's credit decides when a missing node has failed.
type NodeStateRecord struct {
	Schema      uint8  `json:"schema"`
	State       string `json:"state"`
	SinceUnixMs int64  `json:"since_unix_ms"`
	Reason      string `json:"reason"`
	Actor       string `json:"actor"`
	// EverHeartbeat: the node was seen alive. Until then it is not missing.
	EverHeartbeat bool `json:"ever_heartbeat"`
	// MissingCreditStartUs is the rebuild clock's credit when the node became missing.
	MissingCreditStartUs uint64 `json:"missing_credit_start_us"`
}

// AbsentNodeState is the state of a node without a record: active, never seen alive.
func AbsentNodeState() NodeStateRecord {
	return NodeStateRecord{Schema: NodeStateSchema, State: NodeActive}
}

func (r NodeStateRecord) enter(state string, nowMs int64, reason, actor string) NodeStateRecord {
	return NodeStateRecord{Schema: NodeStateSchema, State: state, SinceUnixMs: nowMs, Reason: reason, Actor: actor, EverHeartbeat: r.EverHeartbeat}
}

// The transitions return the next record and whether it differs: an unchanged one is not written.

// Heartbeat records a node's first heartbeat, and makes a missing node active. A failed one stays
// failed.
func (r NodeStateRecord) Heartbeat(nowMs int64, actor string) (NodeStateRecord, bool) {
	var reason string
	switch {
	case r.State == NodeMissing:
		reason = "heartbeat resumed"
	case r.State == NodeActive && !r.EverHeartbeat:
		reason = "first heartbeat"
	default:
		return r, false
	}
	n := r.enter(NodeActive, nowMs, reason, actor)
	n.EverHeartbeat = true
	return n, true
}

// Miss makes an active node missing, its wait counted from creditUs. The caller saw its liveness
// absent. A node never seen alive stays active.
func (r NodeStateRecord) Miss(nowMs int64, creditUs uint64, actor string) (NodeStateRecord, bool) {
	if r.State != NodeActive || !r.EverHeartbeat {
		return r, false
	}
	n := r.enter(NodeMissing, nowMs, "liveness lapsed", actor)
	n.MissingCreditStartUs = creditUs
	return n, true
}

// TimeOut makes a missing node failed once the clock has credited the policy's wait since it
// became missing. A disabled policy fails none.
func (r NodeStateRecord) TimeOut(nowMs int64, p RebuildPolicy, creditUs uint64, actor string) (NodeStateRecord, bool) {
	if r.State != NodeMissing || !p.Enabled || creditUs < r.MissingCreditStartUs ||
		creditUs-r.MissingCreditStartUs < uint64(p.WaitSeconds)*1_000_000 {
		return r, false
	}
	return r.enter(NodeFailed, nowMs, fmt.Sprintf("missing longer than %d s", p.WaitSeconds), actor), true
}

// Fail makes any node failed. One that is failed keeps its first reason. For a record that cannot
// be read, the caller starts from AbsentNodeState.
func (r NodeStateRecord) Fail(nowMs int64, reason, actor string) (NodeStateRecord, bool) {
	if r.State == NodeFailed {
		return r, false
	}
	return r.enter(NodeFailed, nowMs, reason, actor), true
}

// Admit makes a failed node active if it is alive, else missing with a new wait from creditUs.
func (r NodeStateRecord) Admit(nowMs int64, alive bool, creditUs uint64, reason, actor string) (NodeStateRecord, bool) {
	if r.State != NodeFailed {
		return r, false
	}
	if alive {
		n := r.enter(NodeActive, nowMs, reason, actor)
		n.EverHeartbeat = true
		return n, true
	}
	n := r.enter(NodeMissing, nowMs, reason, actor)
	n.MissingCreditStartUs = creditUs
	return n, true
}

// CheckStateReason checks the reason an administrator gives: bounded, and printable, since terminals
// and logs show it.
func CheckStateReason(s string) error {
	if err := checkStateText(s, MaxStateReasonBytes, "reason"); err != nil {
		return err
	}
	return checkPrintable(s, "reason")
}

func checkPrintable(s, what string) error {
	for _, r := range s {
		if !unicode.IsPrint(r) { // of the spaces, only U+0020 is
			return fmt.Errorf("%w: %s has a character that is not printable, %U", ErrInvalid, what, r)
		}
	}
	return nil
}

func checkStateText(s string, max int, what string) error {
	if len(s) > max {
		return fmt.Errorf("%w: %s exceeds %d bytes", ErrInvalid, what, max)
	}
	if !utf8.ValidString(s) {
		return fmt.Errorf("%w: %s is not UTF-8", ErrInvalid, what)
	}
	return nil
}

// Validate accepts text that is not printable: a stored record that has some stays readable. Only
// EncodeNodeState refuses it.
func (r NodeStateRecord) Validate() error {
	if r.Schema != NodeStateSchema {
		return fmt.Errorf("%w: node state schema %d", ErrInvalid, r.Schema)
	}
	switch r.State {
	case NodeActive, NodeMissing, NodeFailed:
	default:
		return fmt.Errorf("%w: node state %q", ErrInvalid, r.State)
	}
	if r.SinceUnixMs < 0 {
		return fmt.Errorf("%w: node state time", ErrInvalid)
	}
	if r.State != NodeMissing && r.MissingCreditStartUs != 0 {
		return fmt.Errorf("%w: node state wait without missing", ErrInvalid)
	}
	if err := checkStateText(r.Reason, MaxStateReasonBytes, "reason"); err != nil {
		return err
	}
	return checkStateText(r.Actor, MaxStateActorBytes, "actor")
}

func EncodeNodeState(r NodeStateRecord) ([]byte, error) {
	if err := r.Validate(); err != nil {
		return nil, err
	}
	if err := errors.Join(checkPrintable(r.Reason, "reason"), checkPrintable(r.Actor, "actor")); err != nil {
		return nil, err
	}
	return marshalBound(r, MaxNodeStateRecordBytes, "node state")
}

// DecodeNodeState strictly reads a stored state. An absent record is AbsentNodeState, never an
// empty value.
func DecodeNodeState(b []byte) (NodeStateRecord, error) {
	var r NodeStateRecord
	fields := []string{"schema", "state", "since_unix_ms", "reason", "actor", "ever_heartbeat", "missing_credit_start_us"}
	if err := DecodeStateRecord(b, MaxNodeStateRecordBytes, "node state", fields, &r); err != nil {
		return NodeStateRecord{}, err
	}
	return r, nil
}

// DecodeStateRecord strictly reads one of the rebuild's stored records: exactly these fields, and nothing
// after them.
func DecodeStateRecord(b []byte, max int, what string, fields []string, r interface{ Validate() error }) error {
	// encoding/json replaces invalid UTF-8 instead of refusing it.
	if !utf8.Valid(b) {
		return fmt.Errorf("%s: data loss: not UTF-8", what)
	}
	if _, err := decodeStrict(b, max, what, fields, fields, r); err != nil {
		return err
	}
	if err := r.Validate(); err != nil {
		return fmt.Errorf("%s: data loss: %w", what, err)
	}
	return nil
}

// RebuildPolicy is the cluster's rebuild setting. Enabled gates only what the service does by
// itself: failing a missing node, and the rebuild's requests.
type RebuildPolicy struct {
	Schema      uint8  `json:"schema"`
	WaitSeconds uint32 `json:"wait_seconds"`
	Enabled     bool   `json:"enabled"`
}

// DefaultRebuildPolicy is the policy of a cluster that never set one: off.
func DefaultRebuildPolicy() RebuildPolicy {
	return RebuildPolicy{Schema: NodeStateSchema, WaitSeconds: DefaultRebuildWaitSeconds}
}

func (p RebuildPolicy) Validate() error {
	if p.Schema != NodeStateSchema {
		return fmt.Errorf("%w: rebuild policy schema %d", ErrInvalid, p.Schema)
	}
	if p.WaitSeconds < MinRebuildWaitSeconds || p.WaitSeconds > MaxRebuildWaitSeconds {
		return fmt.Errorf("%w: rebuild wait of %d s: want %d to %d", ErrInvalid, p.WaitSeconds, MinRebuildWaitSeconds, MaxRebuildWaitSeconds)
	}
	return nil
}

func EncodeRebuildPolicy(p RebuildPolicy) ([]byte, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	return marshalBound(p, MaxRebuildPolicyRecordBytes, "rebuild policy")
}

// DecodeRebuildPolicy strictly reads a stored policy. An absent one is DefaultRebuildPolicy.
func DecodeRebuildPolicy(b []byte) (RebuildPolicy, error) {
	var p RebuildPolicy
	fields := []string{"schema", "wait_seconds", "enabled"}
	if err := DecodeStateRecord(b, MaxRebuildPolicyRecordBytes, "rebuild policy", fields, &p); err != nil {
		return RebuildPolicy{}, err
	}
	return p, nil
}

// RebuildClock is the stored credit: the time in which the service could have received a missing
// node's heartbeat.
type RebuildClock struct {
	Schema     uint8  `json:"schema"`
	CreditedUs uint64 `json:"credited_us"`
	// Sequence counts the clock's writes.
	Sequence uint64 `json:"sequence"`
	// Nonce is the ownership that wrote it: 32 lower-case hex digits.
	Nonce string `json:"nonce"`
}

// NewRebuildClock is the first owner's clock, without credit.
func NewRebuildClock(nonce string) RebuildClock {
	return RebuildClock{Schema: NodeStateSchema, Nonce: nonce}
}

// Next is the owner's write after c: it sets the credit to baseUs, which the owner read when it
// took the ownership, plus earnedUs since. Credit never decreases.
func (c RebuildClock) Next(baseUs, earnedUs uint64, nonce string) (RebuildClock, error) {
	if baseUs > math.MaxUint64-earnedUs || c.Sequence == math.MaxUint64 {
		return RebuildClock{}, fmt.Errorf("%w: rebuild clock", ErrOverflow)
	}
	n := RebuildClock{Schema: NodeStateSchema, CreditedUs: baseUs + earnedUs, Sequence: c.Sequence + 1, Nonce: nonce}
	if n.CreditedUs < c.CreditedUs {
		return RebuildClock{}, fmt.Errorf("%w: rebuild clock from %d back to %d us", ErrInvalid, c.CreditedUs, n.CreditedUs)
	}
	return n, n.Validate()
}

func (c RebuildClock) Validate() error {
	if c.Schema != NodeStateSchema {
		return fmt.Errorf("%w: rebuild clock schema %d", ErrInvalid, c.Schema)
	}
	if !ValidOperationID(c.Nonce) {
		return fmt.Errorf("%w: rebuild clock nonce", ErrInvalid)
	}
	return nil
}

func EncodeRebuildClock(c RebuildClock) ([]byte, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return marshalBound(c, MaxRebuildClockRecordBytes, "rebuild clock")
}

func DecodeRebuildClock(b []byte) (RebuildClock, error) {
	var c RebuildClock
	fields := []string{"schema", "credited_us", "sequence", "nonce"}
	if err := DecodeStateRecord(b, MaxRebuildClockRecordBytes, "rebuild clock", fields, &c); err != nil {
		return RebuildClock{}, err
	}
	return c, nil
}
