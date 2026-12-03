package aichange

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

const proposalAcceptanceSchemaURL = "https://github.com/Levango7/Levee/contracts/ai-change/v1/proposal-acceptance.schema.json"

// ProposalAcceptance is LEVEE's deterministic response to a proposal. It is
// evidence that LEVEE received a revision and, when compilation succeeded,
// which Change and plan it produced. It is never an approval or an execution
// record.
type ProposalAcceptance struct {
	SchemaVersion  string      `json:"schema_version"`
	ProposalID     string      `json:"proposal_id"`
	Revision       int         `json:"revision"`
	TenantID       string      `json:"tenant_id"`
	ProposalDigest Digest      `json:"proposal_digest"`
	State          string      `json:"state"`
	ChangeID       string      `json:"change_id,omitempty"`
	PlanHash       string      `json:"plan_hash,omitempty"`
	ManifestDigest *Digest     `json:"manifest_digest,omitempty"`
	ApprovalState  string      `json:"approval_state"`
	Errors         []ErrorItem `json:"errors"`
	ReceivedAt     time.Time   `json:"received_at"`
}

// Acceptance states. Only the subset this intake path can produce is declared
// here; the schema also admits later lifecycle states because replays read the
// current Change state rather than freezing the intake snapshot.
const (
	AcceptanceReceived           = "received"
	AcceptanceCompiling          = "compiling"
	AcceptanceNeedsRepair        = "needs_repair"
	AcceptanceDraftCreated       = "draft_created"
	AcceptanceAwaitingApproval   = "awaiting_approval"
	AcceptanceApproved           = "approved"
	AcceptanceExecuting          = "executing"
	AcceptanceCompleted          = "completed"
	AcceptanceFailed             = "failed"
	AcceptanceCancelled          = "cancelled"
	AcceptanceRolledBack         = "rolled_back"
	AcceptanceRolledBackPartial  = "rolled_back_partial"
	AcceptanceRollbackIncomplete = "rollback_incomplete"
	AcceptanceInterrupted        = "interrupted"
	AcceptanceArchived           = "archived"
)

const (
	ApprovalNotCompiled = "not_compiled"
	ApprovalPending     = "pending"
	ApprovalApproved    = "approved"
	ApprovalRejected    = "rejected"
	ApprovalNotRequired = "not_required"
)

//go:embed proposal-acceptance.schema.json
var proposalAcceptanceSchemaJSON []byte

var (
	proposalAcceptanceSchemaOnce sync.Once
	proposalAcceptanceSchema     *jsonschema.Schema
	proposalAcceptanceSchemaErr  error
)

// ValidateProposalAcceptance holds the response to the same closed schema the
// consumer parses. It is deliberately not part of constructing an acceptance:
// a missing field must fail a test, not be silently backfilled with a value
// the server never observed.
func ValidateProposalAcceptance(a *ProposalAcceptance) error {
	if a == nil {
		return errors.New("nil proposal acceptance")
	}
	raw, err := json.Marshal(a)
	if err != nil {
		return err
	}
	var doc interface{}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return err
	}
	proposalAcceptanceSchemaOnce.Do(func() {
		compiler := jsonschema.NewCompiler()
		compiler.AssertFormat()
		for resourceURL, schema := range map[string][]byte{
			proposalAcceptanceSchemaURL: proposalAcceptanceSchemaJSON,
			commonSchemaURL:             commonSchemaJSON,
		} {
			parsed, perr := jsonschema.UnmarshalJSON(bytes.NewReader(schema))
			if perr != nil {
				proposalAcceptanceSchemaErr = perr
				return
			}
			if aerr := compiler.AddResource(resourceURL, parsed); aerr != nil {
				proposalAcceptanceSchemaErr = aerr
				return
			}
		}
		proposalAcceptanceSchema, proposalAcceptanceSchemaErr = compiler.Compile(proposalAcceptanceSchemaURL)
	})
	if proposalAcceptanceSchemaErr != nil {
		return proposalAcceptanceSchemaErr
	}
	if err := proposalAcceptanceSchema.Validate(doc); err != nil {
		return fmt.Errorf("invalid proposal acceptance: %w", err)
	}
	return nil
}

// NewProposalAcceptance builds the only success-shaped acceptance this slice
// emits. Callers must supply the observed digest and tenant; nothing here
// invents a Change, plan hash or approval state.
func NewProposalAcceptance(proposal *ChangeProposal, digest, tenantID, state, approvalState string, receivedAt time.Time) *ProposalAcceptance {
	return &ProposalAcceptance{
		SchemaVersion:  SchemaVersion,
		ProposalID:     proposal.ProposalID,
		Revision:       proposal.Revision,
		TenantID:       tenantID,
		ProposalDigest: Digest{Alg: "sha256", Value: digest},
		State:          state,
		ApprovalState:  approvalState,
		Errors:         []ErrorItem{},
		ReceivedAt:     receivedAt.UTC(),
	}
}
