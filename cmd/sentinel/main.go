package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/karimzakzouk/sentinel/internal/actor"
	"github.com/karimzakzouk/sentinel/internal/api"
	"github.com/karimzakzouk/sentinel/internal/config"
	"github.com/karimzakzouk/sentinel/internal/detect"
	"github.com/karimzakzouk/sentinel/internal/discovery"
	"github.com/karimzakzouk/sentinel/internal/engine"
	"github.com/karimzakzouk/sentinel/internal/fixagent"
	"github.com/karimzakzouk/sentinel/internal/forge"
	"github.com/karimzakzouk/sentinel/internal/graph"
	"github.com/karimzakzouk/sentinel/internal/investigate"
	"github.com/karimzakzouk/sentinel/internal/judge"
	"github.com/karimzakzouk/sentinel/internal/ledger"
	"github.com/karimzakzouk/sentinel/internal/llm"
	"github.com/karimzakzouk/sentinel/internal/notify"
	"github.com/karimzakzouk/sentinel/internal/policy"
	"github.com/karimzakzouk/sentinel/internal/resolver"
	"github.com/karimzakzouk/sentinel/internal/status"
	"github.com/karimzakzouk/sentinel/internal/store"
	"github.com/karimzakzouk/sentinel/internal/verify"
	"github.com/karimzakzouk/sentinel/pkg/core"
	"github.com/karimzakzouk/sentinel/pkg/plugin"
	"github.com/karimzakzouk/sentinel/plugins/ebpf"
	"github.com/karimzakzouk/sentinel/plugins/gitops"
	k8splugin "github.com/karimzakzouk/sentinel/plugins/kubernetes"
	"github.com/karimzakzouk/sentinel/plugins/prober"
	"github.com/karimzakzouk/sentinel/plugins/sandbox"
	"github.com/spf13/cobra"
	k8sdiscovery "k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	k8s "k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

const version = "3.0.0-alpha"

func main() {
	var cfgPath string
	var namespace string

	root := &cobra.Command{
		Use:   "sentinel",
		Short: "Sentinel v3 — Always-on AI engineer that fixes production incidents",
	}
	root.PersistentFlags().StringVarP(&cfgPath, "config", "c", "", "Path to sentinel.yaml config file")

	serveCmd := &cobra.Command{
		Use:   "serve",
		Short: "Run Sentinel agent, plugins, and HTTP API/UI",
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runServe(cmd.Context(), cfgPath, namespace)
		},
	}
	serveCmd.Flags().StringVarP(&namespace, "namespace", "n", "", "Kubernetes namespace to watch (empty = all namespaces)")

	verifyLedgerCmd := &cobra.Command{
		Use:   "ledger-verify",
		Short: "Verify the SHA-256 hash chain of the audit ledger",
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := config.Load(cfgPath)
			if err != nil {
				return err
			}
			st, err := store.Open(cmd.Context(), cfg.Storage)
			if err != nil {
				return err
			}
			defer func() { _ = st.Close() }()
			n, err := ledger.New(st).VerifyChain(cmd.Context())
			if err != nil {
				return err
			}
			fmt.Printf("OK: verified %d hash-chained ledger entries\n", n)
			return nil
		},
	}

	policyCheckCmd := &cobra.Command{
		Use:   "policy-check",
		Short: "Compile and validate CEL policy rules",
		RunE: func(_ *cobra.Command, _ []string) error {
			cfg, err := config.Load(cfgPath)
			if err != nil {
				return err
			}
			ps, err := loadPolicySet(cfg)
			if err != nil {
				return err
			}
			if _, err := policy.NewCELEngine(ps); err != nil {
				return err
			}
			fmt.Printf("OK: compiled %d CEL policy rules (default_mode=%s)\n", len(ps.Rules), ps.DefaultMode)
			return nil
		},
	}

	versionCmd := &cobra.Command{
		Use:   "version",
		Short: "Print Sentinel version",
		Run:   func(_ *cobra.Command, _ []string) { fmt.Println("sentinel", version) },
	}

	root.AddCommand(serveCmd, verifyLedgerCmd, policyCheckCmd, versionCmd, newIncidentsCommand(&cfgPath))
	if err := root.Execute(); err != nil {
		os.Exit(1)
	}
}

func runServe(ctx context.Context, cfgPath, namespace string) error {
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	cfg, err := config.Load(cfgPath)
	if err != nil {
		return err
	}
	st, err := store.Open(ctx, cfg.Storage)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	led := ledger.New(st)
	g := graph.New(st)
	reg := plugin.NewRegistry()

	prob := prober.New(5 * time.Second)
	_ = reg.Register(prob)
	var ebpfPlugin *ebpf.Plugin
	adapters, err := gitops.LoadBuiltinAdapters()
	if err != nil {
		return err
	}
	for _, dir := range cfg.AdapterDirs {
		extra, err := plugin.LoadAdaptersFromDir(dir)
		if err != nil {
			return fmt.Errorf("load adapters from %s: %w", dir, err)
		}
		adapters = append(adapters, extra...)
	}

	restCfg, restErr := buildRestConfig()
	// Sandbox driver is config-driven: "local" (default) or "k8s" (sealed pods + deny-all-egress NetworkPolicy).
	var sbx plugin.SandboxPlugin = sandbox.NewLocal()
	if cfg.Sandbox.Driver == "k8s" {
		if restErr == nil {
			kc, kErr := k8s.NewForConfig(restCfg)
			if kErr != nil {
				return fmt.Errorf("sandbox driver k8s: %w", kErr)
			}
			sbx = sandbox.NewK8sWithConfig(kc, restCfg, cfg.Sandbox.Image)
		} else {
			return fmt.Errorf("sandbox driver k8s requires a kubernetes cluster: %w", restErr)
		}
	}
	_ = reg.Register(sbx)
	log.Printf("sandbox driver active: %s", sbx.Info().Name)
	var patcher gitops.PatchClient
	var dynClient dynamic.Interface
	if restErr == nil {
		if dp, dErr := gitops.NewDynamicPatchClient(restCfg); dErr == nil {
			patcher = dp
		}
		if dc, dErr := dynamic.NewForConfig(restCfg); dErr == nil {
			dynClient = dc
		}
	}
	if restErr == nil {
		var discClient k8sdiscovery.DiscoveryInterface
		if dc, dErr := k8sdiscovery.NewDiscoveryClientForConfig(restCfg); dErr == nil {
			discClient = dc
		}
		discoveredAdapters, userAdapterCRs := gitops.DiscoverAdapters(ctx, discClient, dynClient)
		adapters = gitops.MergeAdapters(userAdapterCRs, discoveredAdapters, adapters)
	}
	goEng := gitops.NewEngine(adapters, patcher)

	ps, err := loadPolicySet(cfg)
	if err != nil {
		return err
	}
	polEng, err := policy.NewHotEngine(ps)
	if err != nil {
		return err
	}

	var llmProv llm.Provider
	var llmHTTP *llm.HTTPClient
	var llmBudget *llm.BudgetTracker
	var llmDailyCap *llm.DailyCap
	if cfg.LLM.HasAnyKey() {
		// llmBudget only carries the configured per-incident limits; FixPipeline.Run creates a
		// fresh tracker per incident. The client itself holds no process-wide budget.
		llmBudget = llm.NewBudgetTracker(cfg.LLM.MaxTokensPerRun, cfg.LLM.MaxBudgetUSD)
		llmHTTP = llm.NewHTTPClient(cfg.LLM, nil)
		if spend, ok := st.(store.LLMSpendStore); ok {
			daily := llm.NewDailyCap(spend, cfg.LLM.DailyMaxTokens, cfg.LLM.DailyMaxUSD)
			llmHTTP.WithDailyCap(daily)
			llmDailyCap = daily
		}
		llmProv = llmHTTP
		for _, ep := range cfg.LLM.ResolvedEndpoints() {
			log.Printf("llm endpoint configured: name=%s protocol=%s model=%s base_url=%s key_set=%v",
				ep.Name, ep.Protocol, ep.Model, ep.BaseURL, ep.APIKeyEnv != "" && os.Getenv(ep.APIKeyEnv) != "")
		}
	}

	det := detect.New(cfg.Detection, st, g)
	inv := investigate.New(llmProv, g, reg, led, cfg.LLM.MaxSteps)
	act := actor.New(reg, polEng, st, led, goEng)
	ver := verify.New(cfg.Verification, st, led)
	not := notify.FromConfig(cfg.Notify)
	eng := engine.New(st, led, g, det, inv, act, ver, not).
		WithVerificationConfig(cfg.Verification).
		WithTriggerFixWithoutMitigation(cfg.FixPipeline.ShouldTriggerWithoutMitigation()).
		WithFixTimeout(cfg.FixPipeline.RunTimeout).
		WithSnapshotCollector(engine.SnapshotCollectorFunc(func(vCtx context.Context, entityID core.EntityID) verify.Snapshot {
			snap := prob.CollectSnapshot(vCtx, g, entityID)
			if ebpfPlugin != nil {
				ebpfPlugin.EnrichSnapshot(entityID, &snap)
			}
			return snap
		}))
	if cfg.Detection.IncidentCooldown > 0 {
		eng.WithCooldown(cfg.Detection.IncidentCooldown)
	}
	if llmProv != nil {
		res := resolver.New(cfg.ServiceRepoMap)
		fa := fixagent.New(llmProv, led, cfg.LLM.MaxSteps)
		pins := make(map[string]discovery.RecipeCandidate, len(cfg.PinnedRecipes))
		for k, p := range cfg.PinnedRecipes {
			pins[k] = discovery.RecipeCandidate{
				Source:        "cluster_override",
				SetupCommands: p.SetupCommands,
				TestCommand:   p.TestCommand,
				ListCommand:   p.ListCommand,
				SandboxImage:  p.SandboxImage,
				Env:           p.Env,
				TestFileGlobs: p.TestFileGlobs,
				SkipPatterns:  p.SkipPatterns,
			}
		}
		disc := discovery.New(sbx, llmProv, led).WithPinnedRecipes(pins)
		if restErr == nil {
			if kc, err := k8s.NewForConfig(restCfg); err == nil {
				disc.WithClusterInspector(k8splugin.NewWorkloadDependencyInspector(kc))
			}
		}
		jdg := judge.New(sbx, led).WithDiscoverer(disc).WithLLM(llmProv)
		var fg forge.Client
		if cfg.Forge.TokenEnv != "" && os.Getenv(cfg.Forge.TokenEnv) != "" {
			fg = forge.NewHTTPClient(cfg.Forge)
		}
		maxConc := cfg.FixPipeline.MaxConcurrent
		if maxConc <= 0 {
			maxConc = 2
		}
		eng.WithFixPipeline(engine.NewFixPipeline(res, fa, jdg, fg, cfg.Forge, st, led, not, llmBudget).
			WithEndpointReporter(llmHTTP).
			WithDailyCap(llmDailyCap).
			WithDeferredRetry(cfg.LLM.DeferredRetry).
			WithCandidates(cfg.FixPipeline.Candidates).
			WithMaxConcurrent(maxConc))
	}

	g.OnSignal(func(sCtx context.Context, s core.Signal) {
		newRev := s.Labels["new_revision"] == "true"
		go func(sig core.Signal, nr bool) {
			if _, err := eng.HandleSignal(ctx, sig, "", nr); err != nil {
				log.Printf("signal handling error for %s: %v", sig.EntityID, err)
			}
		}(s, newRev)
	})

	if restErr == nil {
		if kc, err := k8s.NewForConfig(restCfg); err == nil {
			kp := k8splugin.New(kc, namespace).WithDetectionConfig(cfg.Detection).WithDynamicClient(dynClient)
			if err := reg.Register(kp); err != nil {
				return err
			}
			if err := kp.Start(ctx, g); err != nil {
				return fmt.Errorf("start kubernetes plugin: %w", err)
			}
			eng.WithLogFetcher(engine.LogFetcherFunc(func(lCtx context.Context, entityID core.EntityID) string {
				return kp.FetchDeploymentLogs(lCtx, entityID)
			}))
			if cfg.Detection.LogScanInterval > 0 {
				kp.StartLogScanner(ctx, g, cfg.Detection.LogScanInterval, cfg.Detection.LogExcludeNamespaces)
				log.Printf("kubernetes log scanner active (interval=%s, threshold=%d)", cfg.Detection.LogScanInterval, cfg.Detection.LogErrorThreshold)
			}
			log.Printf("kubernetes plugin active (namespace=%q)", namespace)
			if cfg.Policy.WatchCRDs && dynClient != nil {
				_ = k8splugin.StartPolicyWatcher(ctx, dynClient, namespace, polEng)
			}
		}
	} else {
		log.Printf("no kubernetes cluster detected (%v); running API/core in standalone mode", restErr)
	}

	var ebpfK8s k8s.Interface
	if restErr == nil {
		if kc, kErr := k8s.NewForConfig(restCfg); kErr == nil {
			ebpfK8s = kc
		}
	}
	ebpfPlugin = ebpf.New(cfg.EBPF, ebpfK8s).WithChangeChecker(g, cfg.Detection.RolloutRecency).WithSelfTrafficProvider(prob)
	if err := reg.Register(ebpfPlugin); err != nil {
		return err
	}
	_ = ebpfPlugin.Start(ctx, g)

	probeTargets := append([]config.ProbeTargetConfig(nil), cfg.Probes...)
	if restErr == nil {
		if kc, kErr := k8s.NewForConfig(restCfg); kErr == nil {
			existing := make(map[string]bool, len(probeTargets))
			for _, t := range probeTargets {
				existing[t.EntityID] = true
			}
			discovered := prober.DiscoverTargets(ctx, kc, dynClient, namespace, existing)
			probeTargets = append(probeTargets, discovered...)
			if len(discovered) > 0 {
				log.Printf("prober discovered %d target(s) from cluster probes/annotations/ServiceMonitors", len(discovered))
			}
		}
	}
	if len(probeTargets) > 0 {
		prob.Start(ctx, g, probeTargets)
		log.Printf("prober active with %d target(s) (%d configured)", len(probeTargets), len(cfg.Probes))
	}

	eng.StartDeferredFixes(ctx)

	srv := &http.Server{
		Addr: cfg.ListenAddr,
		Handler: api.New(st, led, g, reg, eng, api.SandboxAPI{Enabled: cfg.Sandbox.APIEnabled, Driver: sbx}).
			WithStatusReport(func() any { return status.Build(cfg) }),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		_ = eng.Close()
		_ = reg.CloseAll()
	}()

	log.Printf("sentinel %s listening on %s (mode=%s, storage=%s)", version, cfg.ListenAddr, ps.DefaultMode, cfg.Storage.Driver)
	for _, line := range status.Build(cfg).Lines() {
		log.Print(line)
	}
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}

func loadPolicySet(cfg config.Config) (policy.PolicySet, error) {
	if cfg.Policy.PolicyFile != "" {
		return policy.LoadPolicyFile(cfg.Policy.PolicyFile)
	}
	return policy.Preset(cfg.Policy.Preset, policy.Mode(cfg.Policy.DefaultMode)), nil
}

func buildRestConfig() (*rest.Config, error) {
	if cfg, err := rest.InClusterConfig(); err == nil {
		return cfg, nil
	}
	loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
	return clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loadingRules, &clientcmd.ConfigOverrides{}).ClientConfig()
}
