package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"math"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/OrcaSlicer/OrcaSlicer/server/resolve"
)

type Config struct {
	LocalRun              bool
	SurfaceManifest       string
	ArtifactQualification string
	NativeHealth          *engineHealth
	SourceURL             string
	SourceArchive         string
	DataDir               string
	Listen                string
	Tool                  string
	Resources             string
	SupportFinsNode       string
	SupportFinsCLI        string
	SupportFinsElectron   bool
	JobRoot               string
	StaticDir             string
	BasePath              string
	MaxJobs               int
	JobTimeout            time.Duration
	JobTTL                time.Duration
	MaxUploadSize         int64
	UploadMinRate         int64
	SubmitRate            float64
	SubmitBurst           int
	MaxClientJobs         int
	MaxQueue              int
	BearerToken           string
	DiskQuota             int64
	RequestLog            bool
	Metrics               bool
	TrustedProxies        []netip.Prefix
	AllowedHosts          []string
	PrinterNetwork        string
	Destinations          []destination
	ReleaseFeed           string
	ReleaseToken          string
	PrinterStore          *printerStore
	Options               *cachedResponse
	Engine                EngineBuild
	Handoffs              bool
	PublicURL             string
	HandoffTTL            time.Duration
	MaxHandoffs           int
	HandoffMaxBytes       int64
	ToolheadFilament      bool
}

func env(key, def string) string {
	if v, ok := os.LookupEnv(key); ok {
		return v
	}
	return def
}

func envInt(key string, def int) int {
	if v, err := strconv.Atoi(env(key, "")); err == nil {
		return v
	}
	return def
}

func envDuration(key string, def time.Duration) time.Duration {
	if v, err := time.ParseDuration(env(key, "")); err == nil {
		return v
	}
	return def
}

func envBool(key string) bool {
	v, _ := strconv.ParseBool(env(key, "false"))
	return v
}

func parseConfig(flags *flag.FlagSet, args []string) Config {
	var c Config
	flags.StringVar(&c.SurfaceManifest, "surface-manifest", env("ORCA_WEB_SURFACE_MANIFEST", env("ORCA_WEB_ARTIFACT_MANIFEST", "")), "native identity manifest")
	flags.StringVar(&c.ArtifactQualification, "artifact-qualification", env("ORCA_WEB_ARTIFACT_QUALIFICATION", ""), "exact native reference qualification ready record")
	flags.StringVar(&c.SourceArchive, "source-archive", env("ORCA_WEB_SOURCE_ARCHIVE", ""), "mounted Corresponding Source archive matching build metadata (ORCA_WEB_SOURCE_ARCHIVE)")
	flags.StringVar(&c.SourceURL, "source-url", env("ORCA_WEB_SOURCE_URL", ""), "Corresponding Source repository URL or exact URL containing {revision} (ORCA_WEB_SOURCE_URL)")
	flags.StringVar(&c.DataDir, "data-dir", env("ORCA_WEB_DATA_DIR", "data"), "persistent user preset directory (ORCA_WEB_DATA_DIR)")
	flags.StringVar(&c.Listen, "listen", env("ORCA_WEB_LISTEN", "127.0.0.1:8780"), "listen address (ORCA_WEB_LISTEN)")
	flags.StringVar(&c.Tool, "tool", env("ORCA_WEB_TOOL", "build-nogui/tests/fff_print/nonplanar_slice_tool"), "nonplanar_slice_tool path (ORCA_WEB_TOOL)")
	flags.StringVar(&c.Resources, "resources", env("ORCA_WEB_RESOURCES", "resources"), "resources directory holding profiles/ and nonplanar/ (ORCA_WEB_RESOURCES)")
	flags.StringVar(&c.SupportFinsNode, "support-fins-node", env("ORCA_WEB_SUPPORT_FINS_NODE", ""), "Node 20.10+ or Electron executable for Support Fins (ORCA_WEB_SUPPORT_FINS_NODE)")
	flags.StringVar(&c.SupportFinsCLI, "support-fins-cli", env("ORCA_WEB_SUPPORT_FINS_CLI", ""), "bundled Support Fins CLI path (ORCA_WEB_SUPPORT_FINS_CLI)")
	flags.BoolVar(&c.SupportFinsElectron, "support-fins-electron", envBool("ORCA_WEB_SUPPORT_FINS_ELECTRON"), "use Electron's Node-compatible runtime without a process address-space cap")
	flags.StringVar(&c.JobRoot, "job-root", env("ORCA_WEB_JOB_ROOT", filepath.Join(os.TempDir(), "orca-webapp-jobs")), "scratch directory for job files (ORCA_WEB_JOB_ROOT)")
	flags.StringVar(&c.StaticDir, "static", env("ORCA_WEB_STATIC", "web/dist"), "static front end to serve at / when it exists (ORCA_WEB_STATIC)")
	flags.StringVar(&c.BasePath, "base-path", env("ORCA_WEB_BASE_PATH", ""), "path prefix a reverse proxy forwards without stripping, such as /slicer; requests without it are still served (ORCA_WEB_BASE_PATH)")
	flags.IntVar(&c.MaxJobs, "max-jobs", envInt("ORCA_WEB_MAX_JOBS", 2), "slices running at once; more jobs queue (ORCA_WEB_MAX_JOBS)")
	flags.DurationVar(&c.JobTimeout, "job-timeout", envDuration("ORCA_WEB_JOB_TIMEOUT", 15*time.Minute), "wall-clock limit of one slice; 0 disables (ORCA_WEB_JOB_TIMEOUT)")
	flags.DurationVar(&c.JobTTL, "job-ttl", envDuration("ORCA_WEB_JOB_TTL", 2*time.Hour), "finished job retention; 0 disables automatic expiry (ORCA_WEB_JOB_TTL)")
	flags.Int64Var(&c.MaxUploadSize, "max-upload", int64(envInt("ORCA_WEB_MAX_UPLOAD_MB", 512))<<20, "largest accepted upload in bytes (ORCA_WEB_MAX_UPLOAD_MB in MB)")
	flags.Int64Var(&c.UploadMinRate, "upload-min-rate", int64(envInt("ORCA_WEB_UPLOAD_MIN_RATE", 256<<10)), "minimum multipart bytes per second after ten-second grace (ORCA_WEB_UPLOAD_MIN_RATE)")
	rate, _ := strconv.ParseFloat(env("ORCA_WEB_SUBMIT_RATE", "0"), 64)
	flags.Float64Var(&c.SubmitRate, "submit-rate", rate, "job submission tokens per second per IP; 0 disables (ORCA_WEB_SUBMIT_RATE)")
	flags.IntVar(&c.SubmitBurst, "submit-burst", envInt("ORCA_WEB_SUBMIT_BURST", 1), "submission bucket capacity (ORCA_WEB_SUBMIT_BURST)")
	flags.IntVar(&c.MaxClientJobs, "max-client-jobs", envInt("ORCA_WEB_MAX_CLIENT_JOBS", 0), "active jobs per IP; 0 disables (ORCA_WEB_MAX_CLIENT_JOBS)")
	flags.IntVar(&c.MaxQueue, "max-queue", envInt("ORCA_WEB_MAX_QUEUE", 64), "waiting jobs; -1 unlimited, 0 no waiting (ORCA_WEB_MAX_QUEUE)")
	flags.StringVar(&c.BearerToken, "bearer-token", env("ORCA_WEB_BEARER_TOKEN", ""), "bootstrap admin bearer token (ORCA_WEB_BEARER_TOKEN)")
	quota, _ := strconv.ParseInt(env("ORCA_WEB_DISK_QUOTA", "0"), 10, 64)
	flags.Int64Var(&c.DiskQuota, "disk-quota", quota, "job directory quota in bytes; 0 disables (ORCA_WEB_DISK_QUOTA)")
	flags.BoolVar(&c.RequestLog, "request-log", envBool("ORCA_WEB_REQUEST_LOG"), "JSON request logging (ORCA_WEB_REQUEST_LOG)")
	flags.BoolVar(&c.Metrics, "metrics", envBool("ORCA_WEB_METRICS"), "expose GET /metrics (ORCA_WEB_METRICS)")
	flags.StringVar(&c.PrinterNetwork, "printer-network", env("ORCA_WEB_PRINTER_NETWORK", "lan"), "where printers may live, for printer connections and Send: lan (private IPv4/IPv6 ranges), CIDRs and host names, or off (ORCA_WEB_PRINTER_NETWORK)")
	flags.StringVar(&c.ReleaseFeed, "release-feed", env("ORCA_WEB_RELEASE_FEED", ""), "GitHub owner/repo whose latest release the update notice offers; empty offers none (ORCA_WEB_RELEASE_FEED)")
	flags.StringVar(&c.ReleaseToken, "release-token", env("ORCA_WEB_RELEASE_TOKEN", ""), "token for a private -release-feed, sent only to GitHub's API (ORCA_WEB_RELEASE_TOKEN)")
	flags.BoolVar(&c.Handoffs, "handoffs", envBool("ORCA_WEB_HANDOFFS"), "accept model handoffs at /api/handoffs (ORCA_WEB_HANDOFFS)")
	flags.StringVar(&c.PublicURL, "public-url", env("ORCA_WEB_PUBLIC_URL", ""), "browser-reachable base URL, required with -handoffs (ORCA_WEB_PUBLIC_URL)")
	flags.DurationVar(&c.HandoffTTL, "handoff-ttl", envDuration("ORCA_WEB_HANDOFF_TTL", time.Hour), "how long a handoff may wait to be opened (ORCA_WEB_HANDOFF_TTL)")
	flags.IntVar(&c.MaxHandoffs, "max-handoffs", envInt("ORCA_WEB_MAX_HANDOFFS", 64), "live handoffs (ORCA_WEB_MAX_HANDOFFS)")
	handoffMB := flags.Int("handoff-max-mb", envInt("ORCA_WEB_HANDOFF_MAX_MB", 1024), "total MB of files of live handoffs (ORCA_WEB_HANDOFF_MAX_MB)")
	flags.BoolVar(&c.ToolheadFilament, "toolhead-filament", envBool("ORCA_WEB_TOOLHEAD_FILAMENT"), "show the filament a Moonraker printer reports per toolhead (ORCA_WEB_TOOLHEAD_FILAMENT)")
	proxies := flags.String("trusted-proxies", env("ORCA_WEB_TRUSTED_PROXIES", ""), "comma-separated trusted proxy CIDRs (ORCA_WEB_TRUSTED_PROXIES)")
	allowedHosts := flags.String("allowed-hosts", env("ORCA_WEB_ALLOWED_HOSTS", ""), "comma-separated host names accepted in Host headers without a token (ORCA_WEB_ALLOWED_HOSTS)")
	if err := flags.Parse(args); err != nil {
		log.Fatal(err)
	}
	if err := validateSourceURL(c.SourceURL); err != nil {
		log.Fatal(err)
	}
	c.HandoffMaxBytes = int64(*handoffMB) << 20
	if err := validateHandoffConfig(c); err != nil {
		log.Fatal(err)
	}
	if c.SubmitRate < 0 || math.IsNaN(c.SubmitRate) || math.IsInf(c.SubmitRate, 0) || c.SubmitBurst < 1 || c.MaxClientJobs < 0 || c.MaxQueue < -1 || c.DiskQuota < 0 {
		log.Fatal("invalid public deployment limits")
	}
	if *proxies != "" {
		for _, cidr := range strings.Split(*proxies, ",") {
			prefix, err := netip.ParsePrefix(strings.TrimSpace(cidr))
			if err != nil {
				log.Fatal(err)
			}
			c.TrustedProxies = append(c.TrustedProxies, prefix)
		}
	}
	if *allowedHosts != "" {
		for _, entry := range strings.Split(*allowedHosts, ",") {
			if strings.TrimSpace(entry) == "" {
				continue
			}
			host, err := parseAllowedHost(entry)
			if err != nil {
				log.Fatal(err)
			}
			c.AllowedHosts = append(c.AllowedHosts, host)
		}
	}
	if c.MaxJobs < 1 {
		log.Fatal("max-jobs must be positive")
	}
	if c.JobTimeout < 0 || c.JobTTL < 0 || c.MaxUploadSize <= 0 || c.UploadMinRate <= 0 {
		log.Fatal("max-upload and upload-min-rate must be positive; job-timeout and job-ttl must be nonnegative")
	}
	if c.SourceArchive != "" {
		if abs, err := filepath.Abs(c.SourceArchive); err == nil {
			c.SourceArchive = abs
		}
	}
	for _, p := range []*string{&c.Tool, &c.Resources, &c.JobRoot, &c.StaticDir, &c.DataDir} {
		if abs, err := filepath.Abs(*p); err == nil {
			*p = abs
		}
	}
	for _, p := range []*string{&c.SupportFinsNode, &c.SupportFinsCLI} {
		if *p != "" {
			if abs, err := filepath.Abs(*p); err == nil {
				*p = abs
			}
		}
	}
	return c
}

func startService(cfg *Config) (*JobManager, *resolve.Catalog, error) {
	if _, err := newTokenStore(cfg.DataDir); err != nil {
		return nil, nil, err
	}
	if st, err := os.Stat(filepath.Join(cfg.Resources, "profiles")); err != nil || !st.IsDir() {
		return nil, nil, fmt.Errorf("no profiles directory under %s", cfg.Resources)
	}
	var err error
	if cfg.Destinations, err = loadDestinations(); err != nil {
		return nil, nil, err
	}
	hosts, err := parseHostPolicy(cfg.PrinterNetwork, cfg.Listen)
	if err != nil {
		return nil, nil, err
	}
	if hosts != nil {
		if cfg.PrinterStore, err = loadPrinterStore(filepath.Join(cfg.DataDir, "printers"), cfg.Resources, hosts); err != nil {
			return nil, nil, err
		}
		log.Printf("printer connections: %d saved; printers may live at %s", len(cfg.PrinterStore.printers), hosts)
		if cfg.BearerToken == "" {
			tokens, _ := newTokenStore(cfg.DataDir)
			if !tokens.required() {
				log.Printf("WARNING: printer connections are on without a bearer token; anyone who can reach this service can add printers and start prints")
			}
		}
	}
	if err := checkEngineBuild(cfg); err != nil {
		return nil, nil, err
	}
	if cfg.Options, err = loadOptions(*cfg); err != nil {
		return nil, nil, err
	}
	if err := checkMethodModes(cfg.Options); err != nil {
		return nil, nil, err
	}
	if err := configureResolve(cfg.Options.plain); err != nil {
		return nil, nil, err
	}
	catalog, err := loadCatalog(filepath.Join(cfg.Resources, "catalog"))
	if err != nil {
		return nil, nil, err
	}
	if err := checkStarters(catalog); err != nil {
		return nil, nil, err
	}
	log.Printf("catalog %s: %d printers, %d prints, %d filaments", catalog.Version, len(catalog.Printers), len(catalog.Prints), len(catalog.Filaments))
	jobs, err := NewJobManager(*cfg)
	if err != nil {
		return nil, nil, err
	}
	return jobs, catalog, nil
}

func main() {
	args := os.Args[1:]
	if len(args) > 0 && (args[0] == "--version" || args[0] == "-version" || args[0] == "-v") {
		os.Exit(runCLI([]string{"version"}))
	}
	if len(args) > 0 && args[0] != "serve" && (!strings.HasPrefix(args[0], "-") || slices.Contains([]string{"url", "token"}, strings.SplitN(strings.TrimLeft(args[0], "-"), "=", 2)[0])) {
		args = takeGlobalFlags(args)
		if len(args) == 0 {
			args = []string{"help"}
		}
		os.Exit(runCLI(args))
	}
	if len(args) > 0 && args[0] == "serve" {
		args = args[1:]
	}
	cfg := parseConfig(flag.CommandLine, args)
	if cfg.SourceURL == "" && cfg.SourceArchive == "" {
		log.Printf("WARNING: no Corresponding Source offer configured; operator must set ORCA_WEB_SOURCE_URL or ORCA_WEB_SOURCE_ARCHIVE (AGPL-3.0 section 13)")
	}
	if cfg.SourceArchive != "" {
		if file, err := openSourceArchive(cfg); err != nil {
			log.Printf("WARNING: Corresponding Source archive rejected: %v (AGPL-3.0 section 13)", err)
		} else {
			file.Close()
		}
	}
	jobs, catalog, err := startService(&cfg)
	if err != nil {
		log.Fatal(err)
	}
	srv := &http.Server{Addr: cfg.Listen, Handler: NewServer(cfg, jobs, catalog), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 10 * time.Second, MaxHeaderBytes: 2 << 20}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		<-ctx.Done()
		closeLiveStreams()
		jobs.Shutdown()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			log.Printf("HTTP shutdown: %v", err)
			srv.Close()
		}
		jobs.Cleanup()
	}()
	log.Printf("listening on %s (tool %s, resources %s, jobs %s, %d at once)", cfg.Listen, cfg.Tool, cfg.Resources, cfg.JobRoot, cfg.MaxJobs)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
	<-shutdownDone
}
