package aichange

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/gowebpki/jcs"
	"github.com/santhosh-tekuri/jsonschema/v6"
)

const (
	changeResolutionSchemaURL = "https://github.com/Levango7/Levee/contracts/ai-change/v1/change-resolution.schema.json"
	commonSchemaURL           = "https://github.com/Levango7/Levee/contracts/ai-change/v1/common.schema.json"
)

var (
	ErrInvalidResolution  = errors.New("invalid ai-change/v1 resolution")
	ErrResolutionDigest   = errors.New("resolution content digest mismatch")
	ErrResolutionSemantic = errors.New("resolution semantic validation failed")
)

//go:embed change-resolution.schema.json
var changeResolutionSchemaJSON []byte

//go:embed common.schema.json
var commonSchemaJSON []byte

var (
	resolutionSchemaOnce sync.Once
	resolutionSchema     *jsonschema.Schema
	resolutionSchemaErr  error
)

func compiledChangeResolutionSchema() (*jsonschema.Schema, error) {
	resolutionSchemaOnce.Do(func() {
		compiler := jsonschema.NewCompiler()
		compiler.AssertFormat()
		for url, raw := range map[string][]byte{changeResolutionSchemaURL: changeResolutionSchemaJSON, commonSchemaURL: commonSchemaJSON} {
			doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
			if err != nil {
				resolutionSchemaErr = err
				return
			}
			if err := compiler.AddResource(url, doc); err != nil {
				resolutionSchemaErr = err
				return
			}
		}
		resolutionSchema, resolutionSchemaErr = compiler.Compile(changeResolutionSchemaURL)
	})
	return resolutionSchema, resolutionSchemaErr
}

func ensureJSONEOF(decoder *json.Decoder) error {
	var extra interface{}
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return fmt.Errorf("multiple JSON values")
		}
		return err
	}
	return nil
}

func consumeJSONValue(decoder *json.Decoder) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		seen := make(map[string]struct{})
		for decoder.More() {
			keyToken, err := decoder.Token()
			if err != nil {
				return err
			}
			key, ok := keyToken.(string)
			if !ok {
				return fmt.Errorf("object key must be a string")
			}
			if _, exists := seen[key]; exists {
				return fmt.Errorf("duplicate JSON key %q", key)
			}
			seen[key] = struct{}{}
			if err := consumeJSONValue(decoder); err != nil {
				return err
			}
		}
		_, err = decoder.Token()
		return err
	case '[':
		for decoder.More() {
			if err := consumeJSONValue(decoder); err != nil {
				return err
			}
		}
		_, err = decoder.Token()
		return err
	default:
		return fmt.Errorf("unexpected JSON delimiter %q", delim)
	}
}

func validateJSONShape(raw []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := consumeJSONValue(decoder); err != nil {
		return err
	}
	return ensureJSONEOF(decoder)
}

func decodeStrict(raw []byte, target interface{}) error {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	return ensureJSONEOF(decoder)
}

func (r *ChangeResolution) CanonicalJSON() ([]byte, error) {
	if r == nil {
		return nil, fmt.Errorf("%w: nil resolution", ErrInvalidResolution)
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	return jcs.Transform(raw)
}

func ComputeContentDigest(raw []byte) (string, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value interface{}
	if err := decoder.Decode(&value); err != nil {
		return "", err
	}
	if err := ensureJSONEOF(decoder); err != nil {
		return "", err
	}
	object, ok := value.(map[string]interface{})
	if !ok {
		return "", fmt.Errorf("resolution must be an object")
	}
	delete(object, "content_digest")
	plain, err := json.Marshal(object)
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

func (r *ChangeResolution) RefreshContentDigest() error {
	raw, err := json.Marshal(r)
	if err != nil {
		return err
	}
	digest, err := ComputeContentDigest(raw)
	if err != nil {
		return err
	}
	r.ContentDigest = Digest{Alg: "sha256", Value: digest}
	return nil
}

func (r *ChangeResolution) expectedLearningEligible() bool {
	return r.FinalState == FinalSucceeded && r.AlertResolution == AlertResolved &&
		r.Verification.Status == VerificationPassed && len(r.Verification.Checks) > 0 &&
		r.Rollback.Status == RollbackNotNeeded && r.Audit.Verified && len(r.EvidenceRefs) > 0
}

func (r *ChangeResolution) validateSemantic() error {
	if r.Execution.StepsSucceeded+r.Execution.StepsFailed > r.Execution.StepsTotal ||
		r.Execution.TargetsSucceeded+r.Execution.TargetsFailed > r.Execution.TargetsTotal {
		return fmt.Errorf("%w: execution counts exceed totals", ErrResolutionSemantic)
	}
	if r.StartedAt.IsZero() || r.CompletedAt.IsZero() || r.CompletedAt.Before(r.StartedAt) {
		return fmt.Errorf("%w: completion precedes start", ErrResolutionSemantic)
	}
	if r.Verification.Status == VerificationPassed && len(r.Verification.Checks) == 0 {
		return fmt.Errorf("%w: passed verification requires checks", ErrResolutionSemantic)
	}
	if r.FinalState == FinalRolledBack && r.Rollback.Status != RollbackSucceeded && r.Rollback.Status != RollbackPartial {
		return fmt.Errorf("%w: rolled_back requires succeeded or partial rollback", ErrResolutionSemantic)
	}
	if r.LearningEligible != r.expectedLearningEligible() {
		return fmt.Errorf("%w: learning_eligible does not match the v1 invariant", ErrResolutionSemantic)
	}
	return nil
}

// Finalize computes learning eligibility and the digest from producer facts.
// Callers cannot promote an unverified result by setting the boolean directly.
func (r *ChangeResolution) Finalize() error {
	r.LearningEligible = r.expectedLearningEligible()
	if err := r.RefreshContentDigest(); err != nil {
		return err
	}
	return r.Validate()
}

func (r *ChangeResolution) Validate() error {
	raw, err := r.CanonicalJSON()
	if err != nil {
		return err
	}
	_, err = ParseChangeResolution(raw)
	return err
}

func ParseChangeResolution(raw []byte) (*ChangeResolution, error) {
	if err := validateJSONShape(raw); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidResolution, err)
	}
	instance, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("%w: invalid JSON", ErrInvalidResolution)
	}
	schema, err := compiledChangeResolutionSchema()
	if err != nil {
		return nil, fmt.Errorf("compile embedded schema: %w", err)
	}
	if err := schema.Validate(instance); err != nil {
		return nil, fmt.Errorf("%w: schema validation failed", ErrInvalidResolution)
	}
	var resolution ChangeResolution
	if err := decodeStrict(raw, &resolution); err != nil {
		return nil, fmt.Errorf("%w: unknown or invalid field", ErrInvalidResolution)
	}
	if err := resolution.validateSemantic(); err != nil {
		return nil, err
	}
	digest, err := ComputeContentDigest(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: canonicalization failed", ErrInvalidResolution)
	}
	if resolution.ContentDigest.Alg != "sha256" || resolution.ContentDigest.Value != digest {
		return nil, ErrResolutionDigest
	}
	return &resolution, nil
}
