package main

// D-11 wiring guard: every config field that is validated must either be
// consumed by production code or not exist. Two rules here:
//   - Audit.ExportFormat must be read outside internal/config (it drives the
//     audit export format default in cmd_audit.go).
//   - Credential.Storage and Credential.KeyDerivation were dead knobs (validated
//     but never consumed) and were REMOVED. They must not come back — a field
//     that validates without taking effect is the worst kind of config shape.
//   - Credential.Encryption is a real knob and must stay wired.

import (
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexus/levee/internal/config"
)

func TestD11RemovedCredentialFields(t *testing.T) {
	ct := reflect.TypeOf(config.CredentialConfig{})
	_, storageExists := ct.FieldByName("Storage")
	_, kdfExists := ct.FieldByName("KeyDerivation")
	assert.False(t, storageExists, "credential.storage was a dead knob (validated, never used) and must stay removed")
	assert.False(t, kdfExists, "credential.key_derivation was a dead knob (validated, never used) and must stay removed")
	_, encExists := ct.FieldByName("Encryption")
	assert.True(t, encExists, "credential.encryption is the real, wired knob and must remain")
}

func TestD11AuditExportFormatIsWired(t *testing.T) {
	files := productionGoSources(t) // reused from channel_config_wiring_test.go
	var found bool
	for _, f := range files {
		b, err := os.ReadFile(f)
		require.NoError(t, err)
		if strings.Contains(string(b), "cfg.Audit.ExportFormat") {
			found = true
			break
		}
	}
	assert.True(t, found, "audit.export_format is validated in config but must also be consumed by production code (cmd_audit.go resolveExportFormat)")
}

func TestD11EncryptionIsWired(t *testing.T) {
	files := productionGoSources(t)
	var found bool
	for _, f := range files {
		b, err := os.ReadFile(f)
		require.NoError(t, err)
		if strings.Contains(string(b), "cfg.Credential.Encryption") {
			found = true
			break
		}
	}
	assert.True(t, found, "credential.encryption must be consumed by production code (cmd_serve.go)")
}

// knownUnwiredAuditConfig lists the audit-config fields that do NOT
// reach the audit subsystem today, each with the reason and what
// actually governs the behaviour instead.
//
// Why one now: a reflection-based sweep over AuditConfig found that
// hash_chain, worm_storage AND retention_days were all validated at
// load time, defaulted, and LEVEE_* env-bound — yet none was read
// by production code. The audit subsystem is unconditionally ON:
// the hash chain is built by internal/audit.HashChainBuilder and
// the WORM guarantees are enforced by storage-layer triggers
// (internal/state/migrate.go worm_prevent_*). hash_chain and
// worm_storage were deleted as misleading knobs (the guarantees
// cannot be turned off, and a disable knob would violate tender
// M-02 防篡改). retention_days stays registered: it is the declared
// retention surface for tender M-02 (审计留存 ≥6 个月), but no
// purge consumer exists yet — deleting it would hide the gap.
//
// Wiring them (making the knobs actually toggle the guarantees) or
// deleting them is a PRODUCT decision, not an engineering one: it
// changes the tamper-evidence/worm guarantee and touches the tender
// M-02 requirement (审计留存 ≥6 个月、防篡改、可导出 —
// docs/tender-evidence-pack-2026-11.md). This guard therefore does
// not decide; it registers the inventory so the gap cannot grow
// silently and so a reader cannot mistake a validated knob for an
// effective one. See docs/blocked-items.md D-9 for the channel-config
// precedent.
//
// Keys are the selector the wiring check looks for, i.e.
// `Audit.<Field>`.
// knownUnwiredAuditConfig is empty: audit.retention_days is now
// wired (the retention sweeper in internal/audit/retention.go
// consumes it) and hash_chain / worm_storage were deleted as
// no-ops. The registry stays in place so any future audit-config
// field is policed (wired, or registered here with a reason).
var knownUnwiredAuditConfig = map[string]string{}

// auditConfigSelectors enumerates every field of AuditConfig by
// reflection, so a field added to the config struct shows up here
// without anyone remembering to update a list.
func auditConfigSelectors(t *testing.T) []string {
	t.Helper()
	cfgType := reflect.TypeOf(config.Config{})
	auditField, ok := cfgType.FieldByName("Audit")
	require.True(t, ok, "config.Config has no Audit field")

	var selectors []string
	for i := 0; i < auditField.Type.NumField(); i++ {
		selectors = append(selectors, "Audit."+auditField.Type.Field(i).Name)
	}
	sort.Strings(selectors)
	return selectors
}

func TestAuditConfigFieldsAreWiredOrRegistered(t *testing.T) {
	files := productionGoSources(t)
	contents := make([]string, 0, len(files))
	for _, f := range files {
		b, err := os.ReadFile(f)
		require.NoErrorf(t, err, "read %s", f)
		contents = append(contents, string(b))
	}
	joined := strings.Join(contents, "\n")

	for _, selector := range auditConfigSelectors(t) {
		reason, registered := knownUnwiredAuditConfig[selector]
		wired := strings.Contains(joined, selector)
		switch {
		case wired && registered:
			t.Errorf("%s is wired in production code AND listed as unwired — "+
				"the inventory is stale; drop it from knownUnwiredAuditConfig", selector)
		case wired:
			// The good case: the operator's setting reaches the audit subsystem.
		case registered:
			assert.NotEmptyf(t, reason,
				"%s is registered as unwired but carries no reason — a bare "+
					"'not wired' rots into 'we forgot'", selector)
		default:
			t.Errorf("%s is neither wired into the audit subsystem nor registered in "+
				"knownUnwiredAuditConfig: a config field that validates but does "+
				"nothing is the worst shape a setting can have. Wire it, or register "+
				"it with the reason and what actually governs the behaviour today", selector)
		}
	}
}

func TestKnownUnwiredAuditConfigEntriesStillExist(t *testing.T) {
	existing := map[string]bool{}
	for _, s := range auditConfigSelectors(t) {
		existing[s] = true
	}
	for selector := range knownUnwiredAuditConfig {
		assert.Truef(t, existing[selector],
			"knownUnwiredAuditConfig names %q, which is no longer a field of "+
				"AuditConfig — a stale entry hides the fact that the field was "+
				"removed or renamed", selector)
	}
}

// TestAuditConfigInventoryIsNotEmpty keeps the probe from passing
// vacuously: an empty selector list would make every assertion above
// trivially true. AuditConfig now carries three fields
// (retention_days / export_format / digest_mode); hash_chain and
// worm_storage were deleted as misleading knobs (the guarantees are
// unconditional and cannot be turned off).
func TestAuditConfigInventoryIsNotEmpty(t *testing.T) {
	selectors := auditConfigSelectors(t)
	assert.GreaterOrEqual(t, len(selectors), 3,
		"the audit config inventory shrank — the probe no longer covers the "+
			"fields it is supposed to police")
}
