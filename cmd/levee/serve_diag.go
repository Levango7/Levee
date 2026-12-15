package main

// serve_diag.go holds the serve-command diagnosis and tracing assembly:
// the DiagEngine and topology source construction, the process-wide tracer
// setup and the AI diagnosis reasoner installation. Split from
// cmd_serve.go.

import (
	"context"
	"fmt"
	"net/http"
	"time"

	"github.com/nexus/levee/internal/config"
	"github.com/nexus/levee/internal/diagnosis"
	"github.com/nexus/levee/internal/diagnosis/llm_diag"
	"github.com/nexus/levee/internal/diagnosis/topology"
	"github.com/nexus/levee/internal/grpc"
	"github.com/nexus/levee/internal/log"
	"github.com/nexus/levee/internal/opsmesh"
	"github.com/nexus/levee/internal/tracing"
)

// newServeDiagEngine builds the diagnosis engine for serve mode with the log
// pipeline, the health prober and (when diagnosis.topology.* is configured)
// the APM topology impact-radius stage, using the in-process local executor —
// the same self-diagnosis capability `levee diagnose` provides.
func newServeDiagEngine(cfgIn *config.Config) (*diagnosis.DiagEngine, error) {
	cfg := diagnosis.DiagEngineConfig{
		LogWindow: 15 * time.Minute,
		Timeout:   60 * time.Second,
		Topology:  buildServeTopologySource(cfgIn),
	}
	executor := newLocalExecutor()
	collector, err := diagnosis.NewLogCollector(executor)
	if err != nil {
		return nil, fmt.Errorf("build log collector: %w", err)
	}
	cfg.Collector = collector
	cfg.Analyzer = diagnosis.NewDefaultLogAnalyzer()
	cfg.Prober = diagnosis.NewHealthProber(diagnosis.HealthProberConfig{Executor: executor})
	return diagnosis.NewDiagEngine(cfg), nil
}

// buildServeTopologySource constructs the configured APM topology collector
// (diagnosis.topology.*) for the diagnosis impact-radius stage. Empty
// provider (the default) disables the stage. A configured provider without
// an endpoint, or an unknown provider, degrades with a warning — an optional
// evidence source must not keep the daemon from starting (the
// setupServeTracing contract).
func buildServeTopologySource(cfg *config.Config) diagnosis.TopologySource {
	if cfg == nil {
		return nil
	}
	p := cfg.Diagnosis.Topology
	if p.Provider == "" {
		return nil
	}
	if p.Provider == "opsmesh" {
		// The OpsMesh provider pulls the platform's catalog graph instead of
		// an APM API; it rides the opsmesh.* connection settings.
		if !cfg.OpsMesh.Enabled || cfg.OpsMesh.BaseURL == "" {
			log.Warn("diagnosis.topology.provider=opsmesh requires opsmesh.enabled=true and base_url; topology stage disabled")
			return nil
		}
		client := opsmesh.NewOpsMeshClient(opsmesh.OpsMeshClientConfig{
			BaseURL: cfg.OpsMesh.BaseURL,
			APIKey:  cfg.OpsMesh.APIKey,
		})
		log.Info("diagnosis topology stage enabled (opsmesh catalog)", "tenant", p.TenantID)
		return opsmesh.NewTopologySource(client, p.TenantID)
	}
	if p.Endpoint == "" {
		log.Warn("diagnosis.topology.provider set without endpoint; topology stage disabled",
			"provider", p.Provider)
		return nil
	}
	timeout := p.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	client := &http.Client{Timeout: timeout}
	var collector topology.Collector
	switch p.Provider {
	case "skywalking":
		collector = topology.NewSkyWalkingCollector(p.Endpoint, client)
	case "pinpoint":
		collector = topology.NewPinpointCollector(p.Endpoint, client)
	default:
		log.Warn("diagnosis.topology: unknown provider; topology stage disabled",
			"provider", p.Provider, "supported", "skywalking, pinpoint, opsmesh")
		return nil
	}
	log.Info("diagnosis topology stage enabled", "provider", p.Provider, "endpoint", p.Endpoint)
	return diagnosis.NewTopologyCollectorSource(collector)
}

// setupServeTracing builds the process-wide tracer from the tracing config
// section. Any construction error (e.g. an unsupported exporter) degrades
// to the noop tracer with a warning instead of keeping the daemon from
// starting. It returns a shutdown function for the caller to defer.
func setupServeTracing(cfg *config.Config) func() {
	tracer, tracingShutdown, err := tracing.New(tracing.Config{
		Enabled:     cfg.Tracing.Enabled,
		Exporter:    cfg.Tracing.Exporter,
		Endpoint:    cfg.Tracing.Endpoint,
		ServiceName: "levee",
	})
	if err != nil {
		log.Warn("tracing construction failed, falling back to noop tracer", "error", err)
		tracer, tracingShutdown, _ = tracing.New(tracing.Config{Enabled: false})
	}
	tracing.SetDefault(tracer)
	if cfg.Tracing.Enabled {
		log.Info("tracing enabled", "exporter", cfg.Tracing.Exporter)
	} else {
		log.Info("tracing disabled (configure tracing.enabled to enable)")
	}
	return func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := tracingShutdown(stopCtx); err != nil {
			log.Warn("tracing shutdown failed", "error", err)
		}
		tracing.SetDefault(nil)
	}
}

// installServeDiagnosisReasoner wires the LLM reasoning engine onto the
// diagnosis service when ai.llm is configured. A CONVERGED (corroborated)
// reasoning result refines the report; anything else keeps the rule-based
// answer. Extracted from buildServeServices — that function's cyclomatic
// complexity sits at the lint budget, and this block contributes two decision
// points to it.
func installServeDiagnosisReasoner(diagSvc *grpc.DiagnosisService, cfg *config.Config) {
	llmClient := buildServeLLMClient(cfg)
	if llmClient == nil {
		return
	}
	reasoner, err := llm_diag.NewReasoningEngine(llm_diag.ReasoningEngineConfig{LLM: llmClient})
	if err != nil {
		log.Warn("llm_diag engine unavailable; diagnosis stays rule-based", "error", err)
		return
	}
	diagSvc.WithReasoner(reasoner)
	log.Info("diagnosis llm reasoning enabled")
}
