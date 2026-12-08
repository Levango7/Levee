// cmd_knowledge.go implements the human curation CLI for learned knowledge.
//
// A successful remediation creates a pending candidate, never live knowledge.
// These commands talk to the running gateway (--api + --token) so curation
// uses the same permission gate and the same in-memory learner as execution;
// editing feedback.json behind a running server would be silently overwritten.
//
//	levee knowledge list [--status pending] [--limit 100]
//	levee knowledge show <candidate-id>
//	levee knowledge publish <candidate-id> --reason "..." --expected-version N
//	levee knowledge reject <candidate-id> --reason "..." --expected-version N
//	levee knowledge rollback <candidate-id> --reason "..." --expected-version N
//	levee knowledge negative [--limit 100]
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/nexus/levee/internal/recommend/feedback"
)

var (
	knowledgeOptStatus          string
	knowledgeOptLimit           int
	knowledgeOptReason          string
	knowledgeOptExpectedVersion int
)

func init() {
	RegisterCommand(newKnowledgeCmd())
}

func newKnowledgeCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "knowledge",
		Short: "Review and publish learned knowledge candidates",
		Long: "Effect learning never publishes itself. A successful run creates a pending " +
			"candidate; a human with knowledge:curate can publish, reject or roll it back. " +
			"Use --api and --token to reach the running gateway.",
	}
	cmd.AddCommand(
		newKnowledgeListCmd(),
		newKnowledgeShowCmd(),
		newKnowledgePublishCmd(),
		newKnowledgeRejectCmd(),
		newKnowledgeRollbackCmd(),
		newKnowledgeNegativeCmd(),
	)
	return cmd
}

func newKnowledgeListCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:     "list",
		Aliases: []string{"candidates"},
		Short:   "List knowledge candidates",
		Args:    cobra.NoArgs,
		RunE:    runKnowledgeList,
	}
	cmd.Flags().StringVar(&knowledgeOptStatus, "status", "pending", "filter by pending, published, rejected or rolled_back")
	cmd.Flags().IntVar(&knowledgeOptLimit, "limit", 100, "maximum candidates to return")
	return cmd
}

func newKnowledgeShowCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "show <candidate-id>",
		Short: "Show one knowledge candidate and its decision history",
		Args:  cobra.ExactArgs(1),
		RunE:  runKnowledgeShow,
	}
}

func newKnowledgePublishCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "publish <candidate-id>",
		Short: "Publish a reviewed candidate as live recommendation knowledge",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runKnowledgeDecision(cmd, args[0], "publish")
		},
	}
	cmd.Flags().StringVar(&knowledgeOptReason, "reason", "", "review justification (required)")
	cmd.Flags().IntVar(&knowledgeOptExpectedVersion, "expected-version", -1, "candidate version reviewed (required)")
	return cmd
}

func newKnowledgeRejectCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "reject <candidate-id>",
		Short: "Reject a candidate; it never becomes live knowledge",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runKnowledgeDecision(cmd, args[0], "reject")
		},
	}
	cmd.Flags().StringVar(&knowledgeOptReason, "reason", "", "review justification (required)")
	cmd.Flags().IntVar(&knowledgeOptExpectedVersion, "expected-version", -1, "candidate version reviewed (required)")
	return cmd
}

func newKnowledgeRollbackCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "rollback <candidate-id>",
		Short: "Remove a published candidate from the live knowledge base",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return runKnowledgeDecision(cmd, args[0], "rollback")
		},
	}
	cmd.Flags().StringVar(&knowledgeOptReason, "reason", "", "rollback justification (required)")
	cmd.Flags().IntVar(&knowledgeOptExpectedVersion, "expected-version", -1, "candidate version reviewed (required)")
	return cmd
}

func newKnowledgeNegativeCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "negative",
		Short: "List retained failure and rollback outcomes",
		Args:  cobra.NoArgs,
		RunE:  runKnowledgeNegative,
	}
	cmd.Flags().IntVar(&knowledgeOptLimit, "limit", 100, "maximum samples to return")
	return cmd
}

func runKnowledgeList(cmd *cobra.Command, _ []string) error {
	if strings.TrimSpace(knowledgeOptStatus) == "" {
		return fmt.Errorf("knowledge list: --status cannot be empty [exit=2]")
	}
	path := "/knowledge/candidates?status=" + knowledgeOptStatus + "&limit=" + fmt.Sprint(knowledgeOptLimit)
	body, err := knowledgeRequest(cmd, http.MethodGet, path, nil)
	if err != nil {
		return fmt.Errorf("knowledge list: %w", err)
	}
	var payload struct {
		Candidates []feedback.KnowledgeCandidate `json:"candidates"`
		Count      int                           `json:"count"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return fmt.Errorf("knowledge list: decode response: %w", err)
	}
	if optJSON {
		return PrintJSON(cmd.OutOrStdout(), payload)
	}
	renderKnowledgeCandidates(cmd.OutOrStdout(), payload.Candidates)
	return nil
}

func runKnowledgeShow(cmd *cobra.Command, args []string) error {
	body, err := knowledgeRequest(cmd, http.MethodGet, "/knowledge/candidates/"+args[0], nil)
	if err != nil {
		return fmt.Errorf("knowledge show: %w", err)
	}
	var candidate feedback.KnowledgeCandidate
	if err := json.Unmarshal(body, &candidate); err != nil {
		return fmt.Errorf("knowledge show: decode response: %w", err)
	}
	if optJSON {
		return PrintJSON(cmd.OutOrStdout(), candidate)
	}
	renderKnowledgeCandidate(cmd.OutOrStdout(), &candidate)
	return nil
}

func runKnowledgeDecision(cmd *cobra.Command, id, action string) error {
	reason := strings.TrimSpace(knowledgeOptReason)
	if reason == "" {
		return fmt.Errorf("knowledge %s: --reason is required [exit=2]", action)
	}
	if knowledgeOptExpectedVersion < 0 {
		return fmt.Errorf("knowledge %s: --expected-version is required (read it from knowledge show/list) [exit=2]", action)
	}
	payload, err := json.Marshal(map[string]any{"reason": reason, "expected_version": knowledgeOptExpectedVersion})
	if err != nil {
		return fmt.Errorf("knowledge %s: encode request: %w", action, err)
	}
	body, err := knowledgeRequest(cmd, http.MethodPost, "/knowledge/candidates/"+id+"/"+action, payload)
	if err != nil {
		return fmt.Errorf("knowledge %s: %w", action, err)
	}
	var candidate feedback.KnowledgeCandidate
	if err := json.Unmarshal(body, &candidate); err != nil {
		return fmt.Errorf("knowledge %s: decode response: %w", action, err)
	}
	if optJSON {
		return PrintJSON(cmd.OutOrStdout(), candidate)
	}
	if optQuiet {
		fmt.Fprintln(cmd.OutOrStdout(), candidate.ID)
		return nil
	}
	fmt.Fprintf(cmd.OutOrStdout(), "%s %s: version=%d status=%s\n", action, candidate.ID, candidate.Version, candidate.Status)
	return nil
}

func runKnowledgeNegative(cmd *cobra.Command, _ []string) error {
	body, err := knowledgeRequest(cmd, http.MethodGet, "/knowledge/negative-samples?limit="+fmt.Sprint(knowledgeOptLimit), nil)
	if err != nil {
		return fmt.Errorf("knowledge negative: %w", err)
	}
	var payload struct {
		Samples []feedback.FeedbackRecord `json:"samples"`
		Count   int                       `json:"count"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return fmt.Errorf("knowledge negative: decode response: %w", err)
	}
	if optJSON {
		return PrintJSON(cmd.OutOrStdout(), payload)
	}
	renderNegativeSamples(cmd.OutOrStdout(), payload.Samples)
	return nil
}

// knowledgeRequest performs one gateway request. It uses the global --api and
// --token flags, the same transport contract as the other remote CLI commands.
func knowledgeRequest(cmd *cobra.Command, method, path string, body []byte) ([]byte, error) {
	base := strings.TrimRight(strings.TrimSpace(optAPIURL), "/")
	if base == "" {
		return nil, fmt.Errorf("--api is required (the running gateway URL) [exit=2]")
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, reader)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token := strings.TrimSpace(optAPIToken); token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("http %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return raw, nil
}

func renderKnowledgeCandidates(w io.Writer, candidates []feedback.KnowledgeCandidate) {
	if len(candidates) == 0 {
		fmt.Fprintln(w, "no knowledge candidates")
		return
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tSTATUS\tVERSION\tTARGET\tPATTERN\tCREATED")
	for _, c := range candidates {
		fmt.Fprintf(tw, "%s\t%s\t%d\t%s\t%s\t%s\n",
			c.ID, c.Status, c.Version, c.Applicability.Target, c.Pattern.Name,
			c.CreatedAt.Format(time.RFC3339))
	}
	_ = tw.Flush()
}

func renderKnowledgeCandidate(w io.Writer, c *feedback.KnowledgeCandidate) {
	fmt.Fprintf(w, "ID:          %s\n", c.ID)
	fmt.Fprintf(w, "Status:      %s (version %d)\n", c.Status, c.Version)
	fmt.Fprintf(w, "Target:      %s\n", c.Applicability.Target)
	fmt.Fprintf(w, "Root cause:  %s\n", c.Applicability.RootCause)
	fmt.Fprintf(w, "Condition:   %s\n", c.Pattern.Condition)
	fmt.Fprintf(w, "Fix:         %s\n", c.Pattern.Fix)
	fmt.Fprintf(w, "Source:      %s\n", c.SourceRecordID)
	if c.Legacy {
		fmt.Fprintln(w, "Legacy:      yes (quarantined from a pre-curation snapshot)")
	}
	if c.Decision != nil {
		fmt.Fprintf(w, "Last decision: %s by %s at %s: %s\n",
			c.Decision.Action, c.Decision.Actor, c.Decision.At.Format(time.RFC3339), c.Decision.Reason)
	}
	for _, d := range c.History {
		fmt.Fprintf(w, "  history: %s v%d by %s at %s: %s\n",
			d.Action, d.Version, d.Actor, d.At.Format(time.RFC3339), d.Reason)
	}
}

func renderNegativeSamples(w io.Writer, samples []feedback.FeedbackRecord) {
	if len(samples) == 0 {
		fmt.Fprintln(w, "no negative samples")
		return
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "CREATED\tTARGET\tROOT CAUSE\tROLLBACK\tFIX")
	for _, rec := range samples {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%t\t%s\n",
			rec.CreatedAt.Format(time.RFC3339), rec.Outcome.Target,
			rec.Outcome.RootCause, rec.Outcome.RollbackUsed, rec.Outcome.FixAction)
	}
	_ = tw.Flush()
}
