package aichange

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/gowebpki/jcs"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

const (
	changeProposalSchemaURL = "https://github.com/Levango7/Levee/contracts/ai-change/v1/change-proposal.schema.json"
	RouteOpsMeshLocal       = "opsmesh_local"
	RouteLEVEE              = "levee"
)

var (
	ErrInvalidProposal  = errors.New("invalid ai-change/v1 proposal")
	ErrProposalSemantic = errors.New("proposal semantic validation failed")
	ErrProposalExpired  = errors.New("proposal expired")
	ErrEvidenceExpired  = errors.New("proposal evidence expired")
	ErrProposalSecret   = errors.New("proposal contains credential material")
)

//go:embed change-proposal.schema.json
var changeProposalSchemaJSON []byte

var (
	proposalSchemaOnce sync.Once
	proposalSchema     *jsonschema.Schema
	proposalSchemaErr  error
)

type Principal struct {
	PrincipalID   string `json:"principal_id"`
	PrincipalType string `json:"principal_type"`
	DisplayName   string `json:"display_name,omitempty"`
}

type ProposalSource struct {
	System      string    `json:"system"`
	AlertID     string    `json:"alert_id,omitempty"`
	IncidentID  string    `json:"incident_id,omitempty"`
	CreatedAt   time.Time `json:"created_at"`
	RequestedBy Principal `json:"requested_by"`
}

type ProposalIntent struct {
	Summary     string `json:"summary"`
	ChangeClass string `json:"change_class"`
}

type Target struct {
	TargetID    string            `json:"target_id"`
	Kind        string            `json:"kind"`
	Address     string            `json:"address,omitempty"`
	Environment string            `json:"environment"`
	Labels      map[string]string `json:"labels,omitempty"`
}

type TargetScope struct {
	Environment string   `json:"environment"`
	Targets     []Target `json:"targets"`
}

type ModelInfo struct {
	Provider      string    `json:"provider"`
	Model         string    `json:"model"`
	Version       string    `json:"version"`
	PromptVersion string    `json:"prompt_version"`
	PromptDigest  *Digest   `json:"prompt_digest,omitempty"`
	GeneratedAt   time.Time `json:"generated_at"`
}

type ProposalInference struct {
	Diagnosis        string    `json:"diagnosis"`
	Assumptions      []string  `json:"assumptions"`
	Model            ModelInfo `json:"model"`
	ConfidenceSource string    `json:"confidence_source"`
	ModelConfidence  *float64  `json:"model_confidence"`
	GeneratedAt      time.Time `json:"generated_at"`
}

type ProposedChange struct {
	WorkflowDraft      string   `json:"workflow_draft"`
	RollbackDraft      string   `json:"rollback_draft"`
	ActionTemplateRefs []string `json:"action_template_refs,omitempty"`
	// CredentialRefs are the opaque IDs of the credentials this change needs,
	// resolved against LEVEE's credential store at intake. A reference is not
	// a secret: ErrProposalSecret already rejects any field that carries
	// credential MATERIAL. Declaring the dependency here is what lets the
	// manifest's credential_refs mean something -- before this, a manifest
	// could only ever say "none", so an executed change carried no record of
	// which credentials it consumed.
	CredentialRefs []string `json:"credential_refs,omitempty"`
	DryRunRef      string   `json:"dry_run_ref,omitempty"`
}

type RiskHint struct {
	Code         string `json:"code"`
	SeverityHint string `json:"severity_hint"`
	Rationale    string `json:"rationale"`
}

type RoutingContext struct {
	Route         string   `json:"route"`
	RiskFloor     string   `json:"risk_floor"`
	PolicyVersion string   `json:"policy_version"`
	ReasonCodes   []string `json:"reason_codes"`
}

// ChangeProposal is decision evidence, never an executable task or approval.
type ChangeProposal struct {
	SchemaVersion      string            `json:"schema_version"`
	ProposalID         string            `json:"proposal_id"`
	Revision           int               `json:"revision"`
	PreviousProposalID string            `json:"previous_proposal_id,omitempty"`
	TenantID           string            `json:"tenant_id"`
	Source             ProposalSource    `json:"source"`
	Intent             ProposalIntent    `json:"intent"`
	TargetScope        TargetScope       `json:"target_scope"`
	Evidence           []EvidenceRef     `json:"evidence"`
	Inference          ProposalInference `json:"inference"`
	ProposedChange     ProposedChange    `json:"proposed_change"`
	RiskHints          []RiskHint        `json:"risk_hints"`
	RoutingContext     RoutingContext    `json:"routing_context"`
	ExpiresAt          time.Time         `json:"expires_at"`
	IdempotencyKey     string            `json:"idempotency_key"`
}

func compiledChangeProposalSchema() (*jsonschema.Schema, error) {
	proposalSchemaOnce.Do(func() {
		compiler := jsonschema.NewCompiler()
		compiler.AssertFormat()
		for resourceURL, raw := range map[string][]byte{changeProposalSchemaURL: changeProposalSchemaJSON, commonSchemaURL: commonSchemaJSON} {
			doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
			if err != nil {
				proposalSchemaErr = err
				return
			}
			if err := compiler.AddResource(resourceURL, doc); err != nil {
				proposalSchemaErr = err
				return
			}
		}
		proposalSchema, proposalSchemaErr = compiler.Compile(changeProposalSchemaURL)
	})
	return proposalSchema, proposalSchemaErr
}

func (p *ChangeProposal) CanonicalJSON() ([]byte, error) {
	if p == nil {
		return nil, fmt.Errorf("%w: nil proposal", ErrInvalidProposal)
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	return jcs.Transform(raw)
}

// ComputeProposalDigest returns SHA-256(JCS(proposal)). No digest field is
// added to the proposal itself, so producers and consumers hash identical data.
func ComputeProposalDigest(raw []byte) (string, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value interface{}
	if err := decoder.Decode(&value); err != nil {
		return "", err
	}
	if err := ensureJSONEOF(decoder); err != nil {
		return "", err
	}
	plain, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	canonical, err := jcs.Transform(plain)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:]), nil
}

func (p *ChangeProposal) Digest() (string, error) {
	raw, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	return ComputeProposalDigest(raw)
}

func (p *ChangeProposal) validateSemantic(now time.Time) error {
	if !p.ExpiresAt.After(p.Source.CreatedAt) {
		return fmt.Errorf("%w: expires_at must follow source.created_at", ErrProposalSemantic)
	}
	if !p.ExpiresAt.After(now) {
		return ErrProposalExpired
	}
	if p.Revision > 1 && p.PreviousProposalID == "" {
		return fmt.Errorf("%w: revision>1 requires previous_proposal_id", ErrProposalSemantic)
	}
	seenTargets := make(map[string]struct{}, len(p.TargetScope.Targets))
	for _, target := range p.TargetScope.Targets {
		if _, exists := seenTargets[target.TargetID]; exists {
			return fmt.Errorf("%w: duplicate target_id", ErrProposalSemantic)
		}
		seenTargets[target.TargetID] = struct{}{}
		if target.Environment != p.TargetScope.Environment {
			return fmt.Errorf("%w: target environment differs from target_scope", ErrProposalSemantic)
		}
	}
	for _, evidence := range p.Evidence {
		if evidence.ObservedAt.After(p.ExpiresAt) {
			return fmt.Errorf("%w: evidence observed_at follows proposal expiry", ErrProposalSemantic)
		}
		if evidence.ExpiresAt.Before(evidence.ObservedAt) {
			return fmt.Errorf("%w: evidence expires before observation", ErrProposalSemantic)
		}
		if !evidence.ExpiresAt.After(now) {
			return ErrEvidenceExpired
		}
	}

	// credential_refs are opaque references, so each entry must look like a
	// reference. This check lives here rather than in rejectSecretValues because
	// the shape test needs to know the FIELD: applied to every list it would reject
	// prose such as inference.assumptions, which the generic walker cannot tell
	// apart from a malformed reference.
	for _, ref := range p.ProposedChange.CredentialRefs {
		if !isResourceID(ref) {
			return fmt.Errorf("%w: credential_refs entry %q is not a resource id", ErrProposalSemantic, ref)
		}
	}
	return nil
}

func sensitiveProposalKey(key string) bool {
	normalized := strings.NewReplacer("_", "", "-", "", ".", "").Replace(strings.ToLower(key))
	// credential_refs is the one credential-spelled key that is not sensitive:
	// it holds OPAQUE references (ids resolved against the credential store),
	// not material. Rejecting it would make "this change needs credential X"
	// inexpressible, so a manifest's credential_refs could only ever stay empty
	// and an executed change would carry no record of what it consumed.
	//
	// The exemption is exact-match only: credential_material and db_credential
	// stay sensitive. Declaring a dependency is not the same as letting
	// anything credential-spelled through. What each ref CONTAINS is still
	// checked by rejectSecretValues, which walks into the list.
	if normalized == "credentialrefs" {
		return false
	}
	switch normalized {
	case "password", "passwd", "token", "secret", "apikey", "privatekey", "accesskey", "secretkey", "connectionstring", "dsn", "credential", "credentials", "authorization":
		return true
	}
	// Common prefixed/suffixed spellings: db_password, client_secret,
	// api_token, authorization_header. Exact matching missed these.
	for _, needle := range []string{"password", "passwd", "secret", "token", "apikey", "privatekey", "accesskey", "credential", "authorization"} {
		if strings.Contains(normalized, needle) {
			return true
		}
	}
	return false
}

func containsCredentialMaterial(text string) bool {
	lower := strings.ToLower(text)
	for _, marker := range []string{
		"password=", "passwd=", "pwd=", "api_key=", "apikey=", "secret=", "token=",
		"--password", "--passwd", "--token", "--api-key", "--apikey", "--secret",
		"authorization:",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	// MySQL/MariaDB short password flag: `mysql -psecret` carries the
	// credential with no key to match.
	if strings.Contains(lower, "mysql") || strings.Contains(lower, "mariadb") {
		for _, token := range strings.Fields(text) {
			if strings.HasPrefix(token, "-p") && len(token) > 2 && !strings.HasPrefix(token, "-port") {
				return true
			}
		}
	}
	// AWS access-key IDs and JWT-shaped blobs are credential material even
	// without a key name.
	for _, token := range strings.FieldsFunc(text, func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune("\"'`;,()[]{}", r)
	}) {
		if strings.HasPrefix(token, "AKIA") && len(token) >= 20 {
			return true
		}
		if strings.HasPrefix(token, "eyJ") && len(token) >= 40 {
			return true
		}
	}
	return false
}

func containsCredentialURL(text string) bool {
	tokens := strings.FieldsFunc(text, func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune("\"'`", r)
	})
	for _, token := range tokens {
		token = strings.Trim(token, "\"'`;,()[]{}")
		if !strings.Contains(token, "://") {
			continue
		}
		parsed, err := url.Parse(token)
		if err == nil && parsed.User != nil {
			if _, hasPassword := parsed.User.Password(); hasPassword {
				return true
			}
		}
	}
	return false
}

func rejectSecretValues(value interface{}) error {
	switch typed := value.(type) {
	case map[string]interface{}:
		for key, child := range typed {
			if sensitiveProposalKey(key) && child != nil && fmt.Sprint(child) != "" {
				return ErrProposalSecret
			}
			if err := rejectSecretValues(child); err != nil {
				return err
			}
		}
	case []interface{}:
		for _, child := range typed {
			// A list item is not covered by the key-name scan above, so material
			// smuggled as a list element (a "reference" that is really a password)
			// would otherwise pass. The key scan decides whether a FIELD may hold
			// anything; this decides whether a VALUE may sit in a list at all.
			if text, isText := child.(string); isText {
				if containsCredentialMaterial(text) || containsCredentialURL(text) {
					return ErrProposalSecret
				}
			}
			if err := rejectSecretValues(child); err != nil {
				return err
			}
		}
	case string:
		if strings.Contains(typed, "-----BEGIN") && strings.Contains(typed, "PRIVATE KEY-----") {
			return ErrProposalSecret
		}
		if containsCredentialURL(typed) || containsCredentialMaterial(typed) {
			return ErrProposalSecret
		}
	}
	return nil
}

func (p *ChangeProposal) Validate(now time.Time) error {
	raw, err := p.CanonicalJSON()
	if err != nil {
		return err
	}
	_, err = ParseChangeProposal(raw, now)
	return err
}

func ParseChangeProposal(raw []byte, now time.Time) (*ChangeProposal, error) {
	if err := validateJSONShape(raw); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidProposal, err)
	}
	instance, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("%w: invalid JSON", ErrInvalidProposal)
	}
	schema, err := compiledChangeProposalSchema()
	if err != nil {
		return nil, fmt.Errorf("compile embedded proposal schema: %w", err)
	}
	if err := schema.Validate(instance); err != nil {
		return nil, fmt.Errorf("%w: schema validation failed", ErrInvalidProposal)
	}
	if err := rejectSecretValues(instance); err != nil {
		return nil, err
	}
	var proposal ChangeProposal
	if err := decodeStrict(raw, &proposal); err != nil {
		return nil, fmt.Errorf("%w: unknown or invalid field", ErrInvalidProposal)
	}
	if err := proposal.validateSemantic(now); err != nil {
		return nil, err
	}
	return &proposal, nil
}

func ParseChangeProposalForLEVEE(raw []byte, now time.Time) (*ChangeProposal, error) {
	proposal, err := ParseChangeProposal(raw, now)
	if err != nil {
		return nil, err
	}
	if proposal.RoutingContext.Route != RouteLEVEE {
		return nil, fmt.Errorf("%w: LEVEE only accepts route=levee", ErrProposalSemantic)
	}
	return proposal, nil
}

// isResourceID reports whether s matches the resource_id shape from
// common.schema.json: 1-128 chars, first char alphanumeric, then
// alphanumerics plus . _ : and -. Keeping the shape in code (not just the
// schema) is what lets rejectSecretValues reject a "reference" that is
// really a sentence or a blob of material.
var resourceIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)

func isResourceID(s string) bool {
	return resourceIDPattern.MatchString(s)
}
