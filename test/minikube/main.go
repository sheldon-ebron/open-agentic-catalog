//go:build minikube

// The Minikube harness owns one disposable local cluster and validates the
// packaged Helm deployment without inspecting or changing any caller context.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"
)

// main exits with the isolated Minikube runner's status.
func main() {
	os.Exit(run())
}

// run validates scenario inputs and owns the signal-bounded harness lifecycle, including failure diagnostics, cleanup and successful evidence output.
func run() int {
	spireRenewal := flag.Bool("spire-renewal", false, "qualify projected source credentials between independent Helm releases")
	spireLab := flag.Bool("spire-lab", false, "keep the verified SPIRE profile running until interrupted")
	lab := flag.Bool("argocd-lab", false, "retain the owned Argo CD lab until signaled by its lifecycle command")
	scenario := flag.String("scenario", "basic", "basic, release-upgrade, topology, monitoring, tracing, ui, replicas, semantic, pgbouncer, agntcy, gateway, ans, peers, backstage, backup-restore, search-capacity, autoscaling, cert-manager, vault, spire, flux or argocd")
	upgradeOnly := flag.Bool("upgrade-only", false, "qualify coordinated upgrades only in the topology scenario")
	registryOnly := flag.Bool("registry-only", false, "qualify large Registry synchronization in the topology scenario")
	ansCapture := flag.Bool("ans-capture", false, "capture authentic ANS V1/V2 public verification fixtures; requires --scenario ans")
	ansTrust := flag.Bool("ans-trust", false, "qualify explicit ANS assessment Jobs; requires --scenario ans")
	vaultCleanupTest := flag.String("vault-cleanup-test", "", "test cleanup after failure or interrupt; requires --scenario vault")
	steady := flag.Bool("search-sustained", false, "run the sustained Search campaign on the disposable search-capacity fixture")
	spike := flag.Bool("search-spike", false, "run the spike and recovery Search campaign on the disposable fixture")
	twoMax := flag.Int("search-two-max-rps", 20, "maximum offered Search rate for two API replicas (10-160)")
	threeMax := flag.Int("search-three-max-rps", 20, "maximum offered Search rate for three API replicas (10-160)")
	var settings searchSettings
	flag.StringVar(&settings.DatabaseLimits, "search-db-limits", "1cpu-1gi", "owned PostgreSQL budget: 1cpu-1gi, 1cpu-2gi, 2cpu-2gi, 4cpu-4gi or 6cpu-4gi")
	flag.IntVar(&settings.MaxConnections, "search-db-connections", 100, "owned PostgreSQL max_connections")
	flag.StringVar(&settings.Runtime, "search-runtime", "reference", "runtime pool and worker settings: reference, chart or chart-pool-8")
	registerSearchQualificationFlags(flag.CommandLine, &settings)
	flag.Parse()
	if flag.NArg() != 0 {
		fmt.Fprintln(os.Stderr, "the Minikube harness does not accept positional arguments")
		return 2
	}
	configured, err := loadOptions(*scenario)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	if *steady && *scenario != "search-capacity" {
		fmt.Fprintln(os.Stderr, "--search-sustained requires search-capacity")
		return 2
	}
	if *steady && (min(*twoMax, *threeMax) < 10 || max(*twoMax, *threeMax) > 160) {
		fmt.Fprintln(os.Stderr, "sustained Search rate ceilings must be between 10 and 160")
		return 2
	}
	if *spike && (*scenario != "search-capacity" || *steady) {
		fmt.Fprintln(os.Stderr, "--search-spike requires search-capacity and excludes --search-sustained")
		return 2
	}
	if *spike && os.Getenv("CATALOG_MINIKUBE_TIMEOUT") == "" {
		configured.overallTimeout = 40 * time.Minute
	}
	if err := settings.validate(*scenario, *steady, *spike); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	configured.searchSettings = settings
	configured.searchSpike = *spike
	configured.searchSustained = *steady
	configured.searchMaxRPS = [2]int{*twoMax, *threeMax}
	if (*steady || settings.QualifyReplicas != 0) && os.Getenv("CATALOG_MINIKUBE_TIMEOUT") == "" {
		configured.overallTimeout = 3 * time.Hour
	}
	if *lab && *scenario != "argocd" {
		fmt.Fprintln(os.Stderr, "--argocd-lab requires --scenario argocd")
		return 2
	}
	if *spireRenewal && (*scenario != "spire" || *spireLab) {
		fmt.Fprintln(os.Stderr, "--spire-renewal requires the disposable spire scenario")
		return 2
	}
	if *spireLab && *scenario != "spire" {
		fmt.Fprintln(os.Stderr, "--spire-lab requires --scenario spire")
		return 2
	}
	if *upgradeOnly && *scenario != "topology" {
		fmt.Fprintln(os.Stderr, "--upgrade-only requires --scenario topology")
		return 2
	}
	if *registryOnly && (*scenario != "topology" || *upgradeOnly) {
		fmt.Fprintln(os.Stderr, "--registry-only requires the topology scenario and excludes --upgrade-only")
		return 2
	}
	configured.registryOnly = *registryOnly
	if err := validateVaultCleanupTest(*scenario, *vaultCleanupTest); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 2
	}
	configured.vaultCleanupTest = *vaultCleanupTest
	configured.upgradeOnly = *upgradeOnly
	if *ansCapture && *scenario != "ans" {
		fmt.Fprintln(os.Stderr, "--ans-capture requires --scenario ans")
		return 2
	}
	configured.ansCapture = *ansCapture
	if *ansTrust && (*scenario != "ans" || *ansCapture) {
		fmt.Fprintln(os.Stderr, "--ans-trust requires --scenario ans and excludes --ans-capture")
		return 2
	}
	configured.ansTrust = *ansTrust
	parent, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(parent, configured.overallTimeout)
	defer cancel()
	runner, err := newHarness(ctx, configured)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	// A panic still needs to release the owned profile. The normal reporting
	// path calls cleanup first and its sync.Once makes this fallback a no-op.
	defer func() {
		if err := runner.cleanup(); err != nil {
			fmt.Fprintln(os.Stderr, err)
		}
	}()
	runner.spireRenewal = *spireRenewal
	runner.spireLab = *spireLab
	runner.argoLab = *lab
	if *lab || *spireLab {
		runner.forwardLifetime = parent
	}
	runErr := runner.interopProgress("setup", nil, nil)
	if runErr == nil && *scenario == "search-capacity" {
		ref := &searchReferenceReport{Settings: settings, PoolPerRuntime: settings.pool(), Resources: map[string]string{}}
		runner.report.SearchReference = ref
		ref.Source, runErr = runner.readSearchSource()
	}
	if runErr == nil {
		runErr = runner.execute()
		if ref := runner.report.SearchReference; runErr == nil && ref != nil {
			source, e := runner.readSearchSource()
			if e != nil {
				runErr = e
			} else if source != ref.Source {
				runErr = errors.New("search source changed during measurement")
			}
		}
	}
	if runErr == nil && (*lab || *spireLab) {
		<-parent.Done()
	}
	expectedVaultFault := runner.expectedVaultCleanupFault(runErr)
	if runErr != nil && !expectedVaultFault {
		runner.diagnostics()
		runner.agntcyDiagnostics()
		runner.gatewayDiagnostics()
		runner.ansDiagnostics()
		runner.vaultDiagnostics()
	}
	if *scenario == "argocd" && !*lab {
		runner.captureArgoProgress()
	}
	cleanupErr := runner.cleanup()
	if *scenario == "release-upgrade" {
		if runner.networkReady {
			cleanupErr = errors.Join(cleanupErr, runner.verifyReleaseCleanup())
		}
		cleanupErr = errors.Join(cleanupErr, runner.writeReleaseUpgradeResult(runErr, cleanupErr))
	}
	if *scenario == "argocd" && !*lab {
		cleanupErr = errors.Join(cleanupErr, runner.writeArgoReport(runErr, cleanupErr))
	}
	if *lab {
		cleanupErr = errors.Join(cleanupErr, runner.recordArgoCleanup(runErr, cleanupErr))
	}
	if expectedVaultFault && cleanupErr == nil {
		runErr = nil
		runner.report.Checks = append(runner.report.Checks, "vault-expected-"+configured.vaultCleanupTest+"-cleanup-complete")
	}
	runErr = errors.Join(runErr, runner.interopProgress("finished", runErr, cleanupErr))
	if runner.report.SearchReference != nil {
		runner.report.SearchReference.finishGenerator(runErr, cleanupErr)
		if c := runner.report.SearchReference.Sustained; c != nil {
			c.Verified = runErr == nil && cleanupErr == nil && runner.report.SearchReference.GeneratorVerified && c.Finished

		}
		if c := runner.report.SearchReference.Sustained; settings.QualifyReplicas != 0 && (c == nil || !c.Verified) {
			runErr = errors.Join(runErr, errors.New("search qualification incomplete"))
		}
		if spike := runner.report.SearchReference.Spike; spike != nil {
			spike.Verified = runner.report.SearchReference.GeneratorVerified && spike.Finished
		}
		runErr = errors.Join(runErr, runner.printReport())
	} else if runErr == nil {
		runErr = runner.printReport()
	}
	if err := errors.Join(runErr, cleanupErr); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}
