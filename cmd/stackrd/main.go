package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	_ "time/tzdata" // CRON_TZ and --tz beyond UTC, on hosts without zoneinfo

	"github.com/FyrmForge/hamr/pkg/config"
	"github.com/FyrmForge/hamr/pkg/email"
	"github.com/FyrmForge/hamr/pkg/emailmock"
	"github.com/FyrmForge/hamr/pkg/logging"
	"github.com/FyrmForge/hamr/pkg/middleware"
	"github.com/FyrmForge/hamr/pkg/server"
	"github.com/FyrmForge/stackr/internal/api"
	"github.com/FyrmForge/stackr/internal/api/stream"
	"github.com/FyrmForge/stackr/internal/installspec"
	appmw "github.com/FyrmForge/stackr/internal/middleware"
	"github.com/FyrmForge/stackr/internal/paneldb"
	"github.com/FyrmForge/stackr/internal/panelmaint"
	"github.com/FyrmForge/stackr/internal/selfmetrics"
	"github.com/FyrmForge/stackr/internal/service"
	"github.com/FyrmForge/stackr/internal/ui/components"
	"github.com/FyrmForge/stackr/internal/web"
	"github.com/FyrmForge/stackr/internal/wgapply"
	"github.com/FyrmForge/stackr/internal/worker"
)

// version is set at build time via ldflags.
var version = "dev"

var (
	envPort = config.GetEnvOrDefaultInt("PORT", 8080)
	// HOST: the installer binds the host-network panel to the bridge
	// gateway, so it is reachable from the proxy and not from outside.
	envHost = config.GetEnvOrDefault("HOST", "")
	// DEV_MODE defaults to false (fail closed in prod). Local dev sets
	// DEV_MODE=true via .env so the scaffolded `.env` ships with it set
	// explicitly. This makes the STRIPE_MOCK production guard actually
	// guard — a leftover STRIPE_MOCK=true in a prod deploy without
	// DEV_MODE explicitly set would otherwise slip through.
	envDevMode      = config.GetEnvOrDefaultBool("DEV_MODE", false)
	envBaseURL      = config.GetEnvOrDefault("BASE_URL", "")
	envDataDir      = config.GetEnvOrDefault("DATA_DIR", "./data")
	envDatabasePath = config.GetEnvOrDefault("DATABASE_PATH", "")
	// STACKR_MASTER_KEY encrypts secrets at rest: 64 hex chars. stackrd
	// never makes one up; the installer writes it to $DATA_DIR/keys/master.key,
	// read when the env is unset (DECIDE 14).
	envMasterKey      = config.GetEnvOrDefault("STACKR_MASTER_KEY", "")
	envStaticBaseURL  = config.GetEnvOrDefault("STATIC_BASE_URL", "/static")
	envEmailMock      = config.GetEnvOrDefaultBool("EMAIL_MOCK", false)
	envHamrDevURL     = config.GetEnvOrDefault("HAMR_DEV_URL", "http://localhost:3000")
	envTrustedProxies = config.GetEnvCSV("TRUSTED_PROXIES")
	// STACKR_LIVE=sse turns the live sockets off: every stream stays on EventSource.
	// Once the sockets have proven themselves, the way back goes:
	// server: this switch, liveSSE and its test, Deps.LiveSSE and its gate in
	// internal/web/server.go, WithLiveSSE, LiveSSE, Shell.LiveWS, data-live-ws;
	// browser, ui/ts/live-socket.ts: liveWs, native, logsNative, toNative, inner,
	// probe, fallback, alive, HEALTH_URL and the stored verdict.
	// internal/api/stream/ws.go stays: the terminal and port forward need it.
	envLiveSSE = liveSSE(config.GetEnvOrDefault("STACKR_LIVE", ""))
)

// liveSSE is the STACKR_LIVE switch: exactly "sse" means no live socket.
func liveSSE(v string) bool { return v == "sse" }

func main() {
	generateFlag := flag.Bool("generate", false, "generate static pages and exit")
	versionFlag := flag.Bool("version", false, "print the version and exit")
	openapiFlag := flag.Bool("dump-openapi", false, "print the API's OpenAPI spec and exit")
	flag.Parse()

	if *openapiFlag {
		b, err := api.OpenAPI()
		if err != nil {
			fmt.Fprintln(os.Stderr, "stackrd:", err)
			os.Exit(1)
		}
		fmt.Println(string(b))
		return
	}

	if *versionFlag {
		fmt.Println(version)
		return
	}
	if flag.Arg(0) == "proxy" {
		if err := runProxy(); err != nil {
			fmt.Fprintln(os.Stderr, "stackrd proxy:", err)
			os.Exit(1)
		}
		return
	}
	if flag.Arg(0) == "worker" {
		// The node program: mTLS gatekeeper in front of the local Docker.
		err := func() error {
			cfg, err := workerConfig(flag.Args()[1:])
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			return runWorker(ctx, cfg)
		}()
		if err != nil {
			fmt.Fprintln(os.Stderr, "stackrd worker:", err)
			os.Exit(1)
		}
		return
	}
	if flag.Arg(0) == "create-admin" {
		// The installer's way to make the first account; no route can.
		if err := createAdmin(flag.Args()[1:], os.Stdin, os.Stdout); errors.Is(err, errHasAdmin) {
			os.Exit(3)
		} else if err != nil {
			fmt.Fprintln(os.Stderr, "stackrd create-admin:", err)
			os.Exit(1)
		}
		return
	}
	if flag.Arg(0) == "admin-key" {
		// The restore's way to log the controller's CLI back in.
		if err := adminKey(os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "stackrd admin-key:", err)
			os.Exit(1)
		}
		return
	}
	if flag.Arg(0) == "panel-recovery" {
		if err := recoverPanelAccess(flag.Args()[1:], os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "stackrd panel-recovery:", err)
			os.Exit(1)
		}
		return
	}
	if flag.Arg(0) == "migrate-force" {
		// The operator's way past a failed migration; see docs/guide/troubleshooting.md.
		if err := migrateForce(flag.Args()[1:], os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "stackrd migrate-force:", err)
			os.Exit(1)
		}
		return
	}
	if flag.Arg(0) == "upgrade-swap" {
		// The one-shot helper the self-upgrade launches from the new image.
		if err := service.RunPanelSwap(context.Background()); err != nil {
			fmt.Fprintln(os.Stderr, "stackrd upgrade-swap:", err)
			os.Exit(1)
		}
		return
	}

	if flag.Arg(0) == "worker-swap" {
		// The host helper the controller runs on a node to upgrade its worker.
		if err := runWorkerSwap(flag.Args()[1:]); err != nil {
			fmt.Fprintln(os.Stderr, "stackrd worker-swap:", err)
			os.Exit(1)
		}
		return
	}

	if flag.Arg(0) == "host-run" {
		// The other host helper job: uninstall stackr from the node it runs on.
		if err := runHostRun(flag.Args()[1:]); err != nil {
			fmt.Fprintln(os.Stderr, "stackrd host-run:", err)
			os.Exit(1)
		}
		return
	}

	if flag.NArg() > 0 { // only the subcommands above take an argument
		fmt.Fprintf(os.Stderr, "stackrd: unknown command %q\nusage: stackrd [-generate | -version | -dump-openapi] | proxy | worker | create-admin | admin-key | panel-recovery | upgrade-swap | worker-swap | host-run\n", flag.Arg(0))
		os.Exit(2)
	}

	log := logging.New(!envDevMode)
	slog.SetDefault(log)

	if err := run(log, *generateFlag); err != nil {
		log.Error("stackrd stopped", "error", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger, generate bool) error {
	components.StaticBaseURL = envStaticBaseURL

	// Base URL (CORS).
	baseOrigin, _, err := config.ParseBaseURL(envBaseURL)
	if err != nil {
		return fmt.Errorf("invalid BASE_URL: %w", err)
	}
	components.BaseURL = baseOrigin
	if devModeOnPublicHost(envDevMode, envBaseURL) {
		log.Warn("DEV_MODE is on but BASE_URL is not localhost: the component gallery and dev routes are exposed. Set DEV_MODE=false in production.", "base_url", envBaseURL)
	}

	// Server.
	tcpReady := make(chan struct{})
	srv, err := server.New(
		server.WithHost(envHost),
		server.WithPort(envPort),
		server.WithDevMode(envDevMode),
		server.WithStaticDir("ui/static"),
		server.WithStaticDistDir("ui/dist"),
		server.WithGeneratedDir("generated"),
		// TRUSTED_PROXIES: comma-separated CIDRs of upstream proxies/load
		// balancers allowed to set X-Forwarded-For (drives client-IP detection
		// and the rate-limit key). Empty/unset ignores X-Forwarded-For so a
		// direct client can't spoof its IP; set it to your LB ranges behind one.
		// "cloudflare" trusts Cloudflare's edge ranges, refreshed every 24h.
		server.WithTrustedProxies(envTrustedProxies...),
		server.WithGzipConfig(api.Gzip),
		// open event streams end on shutdown instead of holding it to its
		// timeout. hamr's default ReadHeaderTimeout 10s / IdleTimeout 120s
		// are what stackr set by hand before.
		server.WithHTTPServer(func(s *http.Server) {
			s.RegisterOnShutdown(stream.Stop)
			s.BaseContext = func(net.Listener) context.Context {
				close(tcpReady)
				return context.Background()
			}
		}),
	)
	if err != nil {
		return fmt.Errorf("create server: %w", err)
	}
	srv.Echo().Use(selfmetrics.Middleware(api.Gzip.Skipper))

	if baseOrigin != "" {
		srv.Echo().Use(middleware.CORSWithConfig(middleware.CORSConfig{
			AllowOrigins:     []string{baseOrigin},
			AllowCredentials: true,
		}))
	}

	// Static page generation — no heavy deps needed.
	web.RegisterStaticPages(srv)
	if generate {
		if err := srv.GenerateStatic("generated"); err != nil {
			return fmt.Errorf("generate static pages: %w", err)
		}
		return nil
	}

	if err := checkPanelDB(); err != nil {
		return err
	}
	masterKey, err := masterKey()
	if err != nil {
		return fmt.Errorf("master key: %w", err)
	}
	tlsOff := config.GetEnvOrDefault("STACKR_TLS", "") == "off"
	// The installer's saved answers: the upgrade rebuilds the panel from
	// the same spec the installer ran. None (dev) = no self-upgrade.
	var spec func(string) service.ContainerSpec
	var proxy func(string) service.ContainerSpec
	if in, err := installspec.Load(envDataDir); err == nil {
		spec = panelSpec(in)
		proxy = proxySpec(in)
	}

	fake := fakeHost()
	if fake != "" && !envDevMode {
		return errors.New("STACKR_FAKE_HOST needs DEV_MODE=true: the fake host is for local development only")
	}

	// The service tree: store, migrations, Docker, leaves and flows.
	cfg := service.Config{
		DataDir:    envDataDir,
		DBPath:     envDatabasePath,
		SecretsKey: masterKey,
		KeyFromEnv: envMasterKey != "",
		Restart:    restartPanel,
		// Secure whenever the public URL is https, even with TLS off here
		// (another proxy terminates it); never over a plain-http URL.
		CookieSecure: web.CookieSecure(envBaseURL),
		// Host-only, so the session follows panel_domain to a new host and
		// is never sent to the tiles under the panel's domain.
		CookieDomain:    "",
		Version:         version,
		BaseURL:         baseOrigin,
		InstallID:       config.GetEnvOrDefault("STACKR_INSTALL_ID", "default"),
		TLSOff:          tlsOff,
		ProxyAdmin:      config.GetEnvOrDefault("STACKR_PROXY_ADMIN", ""),
		PanelSpec:       spec,
		ProxySpec:       proxy,
		PanelBind:       envHost,
		PanelPort:       envPort,
		FakeHost:        fake,
		RegistryImports: fake == "",
		ProbeDests:      true,
		MeshWG:          controllerWG(fake),
		MeshRunner:      worker.ExecRunner{},
		MeshWGPort:      config.GetEnvOrDefaultInt("STACKR_MESH_WG_PORT", 0),
		ControllerName:  config.GetEnvOrDefault("STACKR_NODE_NAME", ""),
		HostRoot:        config.GetEnvOrDefault("STACKR_HOST_ROOT", ""),
		// a dev override only: the built-in connector list names the image
		TailscaleImage: config.GetEnvOrDefault("STACKR_TAILSCALE_IMAGE", ""),
		CatalogURL:     installspec.CatalogURL,

		PanelDomain:    config.GetEnvOrDefault("PANEL_DOMAIN", ""),
		RootDomain:     config.GetEnvOrDefault("ROOT_DOMAIN", ""),
		ACMEEmail:      config.GetEnvOrDefault("ACME_EMAIL", ""),
		TrustedProxies: config.GetEnvOrDefault("CADDY_TRUSTED_PROXIES", ""),
	}
	devSettings(log, envDataDir, &cfg)
	// Email sender. In dev mode only (EMAIL_MOCK=true), ships messages to the hamr dev
	// inbox at HAMR_DEV_URL/__hamr/mail. The panel's own mail goes through
	// it instead of the SMTP connector's server.
	var emailSender email.Sender
	if envEmailMock && !envDevMode {
		log.Warn("EMAIL_MOCK is ignored: it only works with DEV_MODE=true")
	} else if envEmailMock {
		emailSender = emailmock.New(envHamrDevURL)
		cfg.MailTransport = emailSender
		log.Info("email mock enabled", "inbox", envHamrDevURL+"/__hamr/mail")
	}
	orch, err := service.New(cfg)
	if err != nil {
		return fmt.Errorf("start service: %w", err)
	}
	defer func() { _ = orch.Close() }()
	startDBTicker(log, envDataDir)
	if fake != "" {
		fctx, stopFake := context.WithCancel(context.Background())
		defer stopFake()
		if err := startFakeWorkers(fctx, orch, fake); err != nil {
			return err
		}
	}

	// One access middleware for both routers.
	access := appmw.NewAccess(orch)

	// registry.<panel host> goes to the registry front, everything else to the panel
	srv.Echo().Pre(orch.RegistryMiddleware(), orch.PanelIngressMiddleware())

	api.RegisterRoutes(srv, &api.Deps{
		Orch:         orch,
		Access:       access,
		CSRFCookie:   web.CSRFCookie(baseOrigin),
		CookieSecure: web.CookieSecure(baseOrigin),
	})

	web.RegisterRoutes(srv, &web.Deps{
		Orch:          orch,
		Access:        access,
		BaseURL:       baseOrigin,
		StaticBaseURL: envStaticBaseURL,
		DevMode:       envDevMode,
		EmailSender:   emailSender,
		GitHubWeb:     cfg.KindOptions["github"]["url"],
		GitHubAvatars: cfg.GitHubAvatars,
		LiveSSE:       envLiveSSE,
	})

	if spec != nil {
		maintenance, err := panelmaint.Listen(envDataDir, tcpReady, srv.Echo())
		if err != nil {
			return fmt.Errorf("start local panel maintenance: %w", err)
		}
		defer func() { _ = maintenance.Close() }()
	}

	log.Info("starting server", "port", envPort, "devMode", envDevMode)
	err = srv.Start()
	// before the deferred closes: a terminal still writes its close rows
	stream.WaitStopped()
	return err
}

// checkPanelDB runs first in every path that touches the database (serve,
// create-admin, admin-key, migrate-force), before any key or database file is
// made: a database that is in a layout change or on a missing disk is refused
// here, so no empty database is seeded.
func checkPanelDB() error {
	// A dev checkout or plain binary has no installer and no swap helper: it
	// moves its own old-path database into db/. Never on an installed panel.
	if _, err := os.Stat(filepath.Join(envDataDir, installspec.File)); err != nil && envDatabasePath == "" {
		if _, err := paneldb.AdoptDev(envDataDir); err != nil {
			return err
		}
	}
	return service.CheckPanelDB(envDataDir, envDatabasePath)
}

// masterKey is STACKR_MASTER_KEY, else the key file the installer wrote. A
// rotation waiting in keys/master.key.next is finished first, so the server
// and the CLI commands all see the key the database is sealed with.
func masterKey() (string, error) {
	return service.LoadMasterKey(context.Background(), envDataDir, envDatabasePath, envMasterKey)
}

// restartPanel ends the process; the container's restart policy starts it
// again, and the boot finishes the master key rotation.
func restartPanel() { _ = syscall.Kill(os.Getpid(), syscall.SIGTERM) }

// adminKeyPrefix starts the create-admin line carrying the admin's first API
// key; stackr-install reads it.
const adminKeyPrefix = "api key: "

// adminOrgPrefix starts admin-key's line naming the org the CLI starts on.
const adminOrgPrefix = "org: "

// errHasAdmin is --check's "nothing to do": the install has its admin.
var errHasAdmin = errors.New("this install already has an admin")

// createAdmin reads the password from the first line of stdin, so it never
// sits in a flag, the environment or `docker inspect`.
//
//	echo "$PASSWORD" | stackrd create-admin --email me@example.com
//	stackrd create-admin --check   exit 0: an admin is needed; 3: one exists
func createAdmin(args []string, stdin io.Reader, out io.Writer) error {
	fs := flag.NewFlagSet("create-admin", flag.ContinueOnError)
	email := fs.String("email", "", "the admin's email (required)")
	check := fs.Bool("check", false, "only report whether an admin is still needed")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := checkPanelDB(); err != nil {
		return err
	}
	key, err := masterKey()
	if err != nil {
		return err
	}
	cfg := service.Config{DataDir: envDataDir, DBPath: envDatabasePath, SecretsKey: key}
	ctx := context.Background()
	if *check {
		need, err := service.NeedsAdmin(ctx, cfg)
		if err != nil {
			return err
		}
		if !need {
			return errHasAdmin
		}
		return nil
	}
	if *email == "" {
		return errors.New("--email is required")
	}
	line, err := bufio.NewReader(stdin).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("read the password from stdin: %w", err)
	}
	u, key, err := service.CreateAdmin(ctx, cfg, *email, strings.TrimRight(line, "\r\n"), "Admin")
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintln(out, "admin", u.Email, "created")
	_, _ = fmt.Fprintln(out, adminKeyPrefix+key) // the installer shows it once
	return nil
}

// adminKey mints a new key for the stackr admin and prints it on the line
// stackr-install reads.
func adminKey(out io.Writer) error {
	if err := checkPanelDB(); err != nil {
		return err
	}
	mk, err := masterKey()
	if err != nil {
		return err
	}
	cfg := service.Config{DataDir: envDataDir, DBPath: envDatabasePath, SecretsKey: mk}
	u, key, org, err := service.MintAdminKey(context.Background(), cfg)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintln(out, "key minted for", u.Email)
	_, _ = fmt.Fprintln(out, adminKeyPrefix+key)
	if org != "" {
		_, _ = fmt.Fprintln(out, adminOrgPrefix+org)
	}
	return nil
}

// migrateForce: no argument reports the schema version, a number forces it.
//
//	stackrd migrate-force      report the version and whether it is dirty
//	stackrd migrate-force 41   set it to 41 without running anything
func migrateForce(args []string, out io.Writer) error {
	if err := checkPanelDB(); err != nil {
		return err
	}
	version := -1
	if len(args) > 1 {
		return errors.New("usage: stackrd migrate-force [version]")
	}
	if len(args) == 1 {
		n, err := strconv.Atoi(args[0])
		if err != nil || n < 0 {
			return fmt.Errorf("not a version: %q", args[0])
		}
		version = n
	}
	return service.ForceMigration(context.Background(), service.Config{DataDir: envDataDir, DBPath: envDatabasePath}, version, out)
}

// proxySpec builds the upgrade's proxy container from the install spec.
func proxySpec(in installspec.Input) func(string) service.ContainerSpec {
	return func(image string) service.ContainerSpec {
		c := installspec.Proxy(image, in)
		ports := map[string]string{}
		for _, p := range c.Ports {
			host, ctr, _ := strings.Cut(p, ":")
			ports[host] = ctr
		}
		return service.ContainerSpec{
			Name: c.Name, Image: c.Image, Cmd: c.Cmd, Env: c.Env, Labels: c.Labels,
			Volumes: c.Volumes, Ports: ports, AnyIP: true, ExtraHosts: c.ExtraHosts, Restart: c.Restart,
		}
	}
}

// panelSpec builds the upgrade's panel container from the install spec.
func panelSpec(in installspec.Input) func(string) service.ContainerSpec {
	return func(image string) service.ContainerSpec {
		in.DisksBind = installspec.HostDisksBind(installspec.HostRoot) // read at each upgrade, never saved
		c := installspec.Panel(image, in)
		// ponytail: Ports and ExtraHosts are not carried; the panel runs on
		// the host network and has neither (the spec test holds that).
		return service.ContainerSpec{
			Name:        c.Name,
			Image:       c.Image,
			Cmd:         c.Cmd,
			Env:         c.Env,
			Labels:      c.Labels,
			Volumes:     c.Volumes,
			HostNetwork: c.HostNetwork,
			CapAdd:      c.CapAdd,
			Restart:     c.Restart,
		}
	}
}

// fakeHost is the fake host's state directory when STACKR_FAKE_HOST is set:
// no root, no tile containers, no firewall rules. Local development only:
// run refuses it without DEV_MODE.
func fakeHost() string {
	if !config.GetEnvOrDefaultBool("STACKR_FAKE_HOST", false) {
		return ""
	}
	return filepath.Join(envDataDir, "fakehost")
}

// controllerWG is the wg applier of the controller's own node: the kernel on
// a real host, none on the fake host (the dev panel must not touch the
// machine's interfaces).
func controllerWG(fake string) wgapply.Applier {
	if fake != "" {
		return nil
	}
	return wgapply.Kernel{}
}

// devModeOnPublicHost: DEV_MODE with a base URL that names a real host, the
// .env.example copied to a prod box. An empty base URL is a local run.
func devModeOnPublicHost(dev bool, baseURL string) bool {
	if !dev || baseURL == "" {
		return false
	}
	u, err := url.Parse(baseURL)
	if err != nil {
		return true
	}
	h := u.Hostname()
	if ip := net.ParseIP(h); ip != nil {
		return !ip.IsLoopback()
	}
	return h != "localhost" && !strings.HasSuffix(h, ".localhost")
}
