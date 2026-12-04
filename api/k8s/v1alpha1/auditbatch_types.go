// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

const (
	// AuditBatchDayLabel selects segments by the UTC day of the entries they hold.
	AuditBatchDayLabel = "kognition.dev/audit-day"
	// AuditBatchAgentLabelPrefix starts one label per agent identity a segment mentions.
	AuditBatchAgentLabelPrefix = "kognition.dev/audit-agent-"
)

// AuditBatch is a sealed, immutable segment of the audit ledger, projected for one
// namespace by the controller. It is a read model: the ConfigMap ledger stays the
// system of record, so deleting a segment loses nothing the reconcile cannot
// rebuild while the ledger batches remain. Segments of a namespace form a hash
// chain by sequence, so a deleted, reordered or altered segment is detectable.
//
// +kubebuilder:object:root=true
// +kubebuilder:printcolumn:name="Sequence",type=integer,JSONPath=`.spec.sequence`
// +kubebuilder:printcolumn:name="From",type=date,JSONPath=`.spec.from`
// +kubebuilder:printcolumn:name="To",type=date,JSONPath=`.spec.to`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`
type AuditBatch struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              AuditBatchSpec `json:"spec"`
}

// AuditBatchSpec holds one segment. digest is SHA-256 over a header line and the
// canonical JSON of each entry (see internal/k8s/audit.SegmentDigest), so a reader
// can verify a segment, and the chain, without trusting the controller.
//
// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="AuditBatch spec is immutable"
// +kubebuilder:validation:XValidation:rule="self.sequence == 1 || has(self.previousDigest)",message="a segment after the first must name the digest it follows"
// +kubebuilder:validation:XValidation:rule="self.to >= self.from",message="to must not precede from"
type AuditBatchSpec struct {
	// +kubebuilder:validation:Minimum=1
	Sequence int64 `json:"sequence"`
	// +optional
	// +kubebuilder:validation:Pattern=`^sha256:[0-9a-f]{64}$`
	PreviousDigest string `json:"previousDigest,omitempty"`
	// +kubebuilder:validation:Pattern=`^sha256:[0-9a-f]{64}$`
	Digest string `json:"digest"`
	// From and To are the earliest and latest entry time, to the second.
	From metav1.Time `json:"from"`
	To   metav1.Time `json:"to"`
	// Sources are the ledger batches this segment covers, each wholly.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=4096
	Sources []AuditBatchSource `json:"sources"`
	// Entries are the ledger entries of the sources, in timestamp order.
	// +kubebuilder:validation:MinItems=1
	// +kubebuilder:validation:MaxItems=4096
	Entries []AuditBatchEntry `json:"entries"`
}

// AuditBatchSource names one ledger batch (a ConfigMap in the controller
// namespace) and how many entries it held, so coverage can be checked exactly.
type AuditBatchSource struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
	// +kubebuilder:validation:Minimum=1
	Entries int32 `json:"entries"`
}

// AuditBatchEntry is one audit entry. Every value is a string or an integer, so
// the entry reads back exactly as written and the digest stays reproducible.
// Details is the entry's JSON text, never an object: the API server would
// reorder keys and rewrite numbers in an object and break the digest. It holds
// identifiers and bounded justification text, never prompts, results or record
// content (ADR-0033, decision 8).
type AuditBatchEntry struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	ID string `json:"id"`
	// Timestamp is RFC 3339 with nanoseconds, in UTC.
	// +kubebuilder:validation:MaxLength=40
	Timestamp string `json:"timestamp"`
	// +optional
	// +kubebuilder:validation:MaxLength=512
	AgentIdentity string `json:"agentIdentity,omitempty"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Workspace string `json:"workspace"`
	// +optional
	// +kubebuilder:validation:MaxLength=253
	Solution string `json:"solution,omitempty"`
	// +optional
	SolutionRevision int64 `json:"solutionRevision,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxLength=256
	SessionID string `json:"sessionId,omitempty"`
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=64
	EventType string `json:"eventType"`
	// +optional
	// +kubebuilder:validation:MaxLength=128
	SubjectKind string `json:"subjectKind,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxLength=512
	SubjectRef string `json:"subjectRef,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxLength=64
	Verb string `json:"verb,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxLength=65536
	Details string `json:"details,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxLength=64
	TraceID string `json:"traceId,omitempty"`
	// +optional
	// +kubebuilder:validation:MaxLength=32
	SpanID string `json:"spanId,omitempty"`
}

// +kubebuilder:object:root=true
type AuditBatchList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []AuditBatch `json:"items"`
}

func init() {
	SchemeBuilder.Register(&AuditBatch{}, &AuditBatchList{})
}
