package wiring

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/nexus/levee/internal/channel"
	"github.com/nexus/levee/internal/executor"
	"github.com/nexus/levee/internal/executor/modules/pg"
	"github.com/nexus/levee/internal/plan"
)

func restorePGFullPayloads(ctx context.Context, ch channel.Channel, target channel.Target, step plan.PlanStep, keys []string, payloads map[string]string) (bool, error) {
	if !isPGSchemaStep(step) {
		return false, nil
	}
	manifests := make([]string, 0)
	for _, key := range keys {
		if strings.HasPrefix(key, pgFullPayloadPrefix) {
			manifests = append(manifests, payloads[key])
		}
	}
	if len(manifests) == 0 {
		return false, nil
	}
	rawSet, err := json.Marshal(manifests)
	if err != nil {
		return false, fmt.Errorf("encode PostgreSQL full snapshot set for %q: %w", step.Name, err)
	}
	args := cloneStepArgs(step.Args)
	args["snapshots"] = string(rawSet)
	args["allow_existing"] = true
	out, err := pg.New().Execute(ctx, "schema_restore", executor.ModuleInput{
		Action: "schema_restore", Args: args, Target: target, Channel: ch,
	})
	if err != nil {
		return false, fmt.Errorf("restore PostgreSQL full snapshot set on %q: %w", target.Host(), err)
	}
	if out.ExitCode != 0 {
		return false, fmt.Errorf("restore PostgreSQL full snapshot set on %q failed: %s", target.Host(), strings.TrimSpace(out.Stderr))
	}
	return true, nil
}

func restorePGSchemaSet(ctx context.Context, ch channel.Channel, target channel.Target, step plan.PlanStep, keys []string, payloads map[string]string) (bool, error) {
	if !isPGSchemaStep(step) {
		return false, nil
	}
	manifests := make([]string, 0)
	for _, key := range keys {
		if strings.HasPrefix(key, pgSchemaPayloadPrefix) {
			manifests = append(manifests, payloads[key])
		}
	}
	if len(manifests) < 2 {
		return false, nil
	}
	rawSet, err := json.Marshal(manifests)
	if err != nil {
		return false, fmt.Errorf("encode PostgreSQL snapshot set for %q: %w", step.Name, err)
	}
	args := cloneStepArgs(step.Args)
	args["snapshots"] = string(rawSet)
	out, err := pg.New().Execute(ctx, "schema_restore", executor.ModuleInput{
		Action: "schema_restore", Args: args, Target: target, Channel: ch,
	})
	if err != nil {
		return false, fmt.Errorf("restore PostgreSQL snapshot set on %q: %w", target.Host(), err)
	}
	if out.ExitCode != 0 {
		return false, fmt.Errorf("restore PostgreSQL snapshot set on %q failed: %s", target.Host(), strings.TrimSpace(out.Stderr))
	}
	return true, nil
}
