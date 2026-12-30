// Command voidgrid-backup-server runs the web UI, API, scheduler and agent
// controller. `voidgrid-backup-server healthcheck` probes a running server.
// `voidgrid-backup-server check host:port` tests DNS and TCP to an address.
package main

import (
	"context"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata" // TZ works in the distroless image, which has no zoneinfo

	"github.com/voidgrid/voidgrid-backup/internal/catalog"
	"github.com/voidgrid/voidgrid-backup/internal/engine"
	"github.com/voidgrid/voidgrid-backup/internal/enroll"
	"github.com/voidgrid/voidgrid-backup/internal/envflag"
	"github.com/voidgrid/voidgrid-backup/internal/health"
	"github.com/voidgrid/voidgrid-backup/internal/logbuf"
	"github.com/voidgrid/voidgrid-backup/internal/netcheck"
	"github.com/voidgrid/voidgrid-backup/internal/pki"
	"github.com/voidgrid/voidgrid-backup/internal/server"
	"github.com/voidgrid/voidgrid-backup/internal/tidy"
	"github.com/voidgrid/voidgrid-backup/internal/version"
	"github.com/voidgrid/voidgrid-backup/internal/webauth"
)

func main() {
	listen := envflag.String("listen", "VB_LISTEN", ":8080", "HTTP address for the UI, API and /healthz")
	agentListen := envflag.String("agent-listen", "VB_AGENT_LISTEN", ":9442", "TLS address agents register on")
	data := envflag.String("data", "VB_DATA", "/data", "directory for everything the server keeps: catalog, CA, session key and Kopia cache")
	poll := envflag.Duration("poll", "VB_POLL", 30*time.Second, "how often to check agents")
	cacheDir := envflag.String("cache-dir", "VB_CACHE_DIR", "", "base directory for Kopia's local cache of repositories the server opens itself, one subdirectory per repository; empty keeps it in the data directory")
	cacheMetadataMB := envflag.Int("cache-metadata-mb", "VB_CACHE_METADATA_MB", 256, "size limit in MiB, per repository, of the metadata cache")
	ipv4Only := envflag.Bool("ipv4-only", "VB_IPV4_ONLY", false, "connect to SFTP and S3 storage over IPv4 only; for hosts without IPv6 whose resolver sometimes returns only an IPv6 address")
	cacheContentMB := envflag.Int("cache-content-mb", "VB_CACHE_CONTENT_MB", 64, "size limit in MiB, per repository, of the file-data cache; 0 turns the whole cache off")
	oidcIssuer := envflag.String("oidc-issuer", "VB_OIDC_ISSUER", "", "OIDC provider issuer URL; empty leaves OIDC off, and signing in is then by recovery code only")
	oidcClientID := envflag.String("oidc-client-id", "VB_OIDC_CLIENT_ID", "", "OIDC client ID")
	oidcClientSecret := envflag.String("oidc-client-secret", "VB_OIDC_CLIENT_SECRET", "", "OIDC client secret")
	oidcRedirectURL := envflag.String("oidc-redirect-url", "VB_OIDC_REDIRECT_URL", "", "OIDC callback URL as the provider sees it, e.g. https://host/auth/callback")
	oidcAllowedEmails := envflag.String("oidc-allowed-emails", "VB_OIDC_ALLOWED_EMAILS", "", "comma-separated allowed identities; empty allows any the provider authenticates")

	args := os.Args[1:]
	if len(args) > 0 && args[0] == "check" {
		netcheck.Main(args[1:])
	}
	healthcheck := len(args) > 0 && args[0] == "healthcheck"
	printToken := len(args) > 0 && args[0] == "token"
	if healthcheck || printToken {
		args = args[1:]
	}
	if err := flag.CommandLine.Parse(args); err != nil {
		fmt.Fprintln(os.Stderr, err) // flag.ExitOnError has exited already; this keeps the check explicit
		os.Exit(2)
	}
	engine.SetIPv4Only(*ipv4Only)
	if printToken {
		tok, err := readToken(*data)
		if err != nil {
			fmt.Fprintln(os.Stderr, "token:", err)
			os.Exit(1)
		}
		fmt.Println(tok)
		return
	}
	if healthcheck {
		url, err := health.LocalURL(*listen, "/healthz")
		if err != nil {
			slog.Error("healthcheck", "err", err)
			os.Exit(1)
		}
		health.Probe(url)
	}
	oidcCfg := webauth.Config{
		Issuer: *oidcIssuer, ClientID: *oidcClientID, ClientSecret: *oidcClientSecret, RedirectURL: *oidcRedirectURL,
		AllowedEmails: splitCommaList(*oidcAllowedEmails),
	}
	// Keep the recent log in memory too, for the Logs page. What goes to
	// stderr (docker logs) is unchanged.
	logs := logbuf.New(2000)
	slog.SetDefault(slog.New(logs.Handler(logbuf.NewStderrHandler(os.Stderr, slog.LevelInfo))))
	cache := engine.CacheConfig{Dir: *cacheDir, MetadataBytes: int64(*cacheMetadataMB) << 20, ContentBytes: int64(*cacheContentMB) << 20}
	if err := run(*listen, *agentListen, *data, *poll, oidcCfg, cache, logs); err != nil {
		slog.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func splitCommaList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// readToken prints the registration token of the server whose data directory
// is data, without starting it. It only reads: the running server creates the
// secret and the certificate.
func readToken(data string) (string, error) {
	cat, err := catalog.Open(filepath.Join(data, "catalog.db"))
	if err != nil {
		return "", err
	}
	defer tidy.CloseWarn("catalog", cat)
	hexSecret, err := cat.GetSetting(context.Background(), "registration_secret")
	if err != nil {
		return "", err
	}
	secret, err := hex.DecodeString(hexSecret)
	if err != nil || len(secret) != enroll.SecretLen {
		return "", errors.New("no registration token yet: start the server once first")
	}
	cert, err := pki.ReadCert(filepath.Join(data, "pki", "registry.crt"))
	if err != nil {
		return "", fmt.Errorf("registration certificate: %w (start the server once first)", err)
	}
	return enroll.Format(secret, cert.Raw), nil
}

func run(listen, agentListen, data string, poll time.Duration, oidcCfg webauth.Config, cache engine.CacheConfig, logs *logbuf.Buffer) error {
	if err := os.MkdirAll(data, 0o700); err != nil {
		return err
	}
	cat, err := catalog.Open(filepath.Join(data, "catalog.db"))
	if err != nil {
		return err
	}
	defer tidy.CloseWarn("catalog", cat)
	pkiDir := filepath.Join(data, "pki")
	ca, err := pki.LoadOrCreateCA(pkiDir)
	if err != nil {
		return err
	}
	clientCert, err := pki.LoadOrCreateClientCert(pkiDir, ca)
	if err != nil {
		return err
	}
	registryCert, err := pki.LoadOrCreateServerTLSCert(pkiDir)
	if err != nil {
		return err
	}
	key, err := webauth.LoadOrCreateSessionKey(data)
	if err != nil {
		return fmt.Errorf("session key: %w", err)
	}
	eng, err := engine.New(filepath.Join(data, "kopia"), server.EngineHost)
	if err != nil {
		return fmt.Errorf("repository engine: %w", err)
	}
	if err := eng.SetCache(cache); err != nil {
		return fmt.Errorf("repository cache: %w", err)
	}
	cache.Log(filepath.Join(data, "kopia"))
	ctrl := &server.Controller{Engine: eng, Catalog: cat, CA: ca, ClientCert: clientCert, RegistryCert: registryCert, SessionKey: key, FlagOIDCConfig: oidcCfg, LogBuf: logs}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Signing in is always required -- with OIDC if configured (as flags
	// here, or saved earlier through the setup wizard / the authentication
	// settings page), with a recovery code alone if not. There is no
	// "every route open" mode. ReloadAuth is also what those two pages
	// call after saving a change, so OIDC can be turned on, off, or
	// reconfigured without restarting the process.
	if err := ctrl.ReloadAuth(ctx); err != nil {
		return fmt.Errorf("oidc: %w", err)
	}
	if ctrl.Auth().OIDCEnabled() {
		slog.Info("OIDC login enabled", "issuer", ctrl.Auth().Issuer())
	} else {
		slog.Info("no OIDC issuer configured: signing in is by recovery code only")
	}
	if done, err := ctrl.SetupComplete(ctx); err != nil {
		return fmt.Errorf("check setup status: %w", err)
	} else if !done {
		tok, err := ctrl.SetupToken(ctx)
		if err != nil {
			return fmt.Errorf("setup token: %w", err)
		}
		slog.Warn("setup is not complete: nothing works until it is",
			"visit", "/setup", "setup_token", tok)
	}
	if n, err := cat.FailInterruptedRuns(ctx, time.Now()); err != nil {
		return err
	} else if n > 0 {
		slog.Warn("marked runs interrupted by the last shutdown as failed", "count", n)
	}
	// Create the registration secret now so `token` can read it, and log
	// where agents register.
	if _, err := ctrl.RegistrationSecret(ctx); err != nil {
		return fmt.Errorf("registration secret: %w", err)
	}
	agentLis, err := net.Listen("tcp", agentListen)
	if err != nil {
		return fmt.Errorf("agent registration listener: %w", err)
	}
	go func() {
		if err := ctrl.ServeRegistry(ctx, agentLis); err != nil {
			slog.Error("agent registration listener", "err", err)
		}
	}()
	slog.Info("agent registration listening", "addr", agentListen, "token", "see the Agents page or run: voidgrid-backup-server token")

	go ctrl.Poll(ctx, poll)
	go ctrl.Schedule(ctx, 30*time.Second)

	// No write timeout: adding or moving a repository answers only when the
	// agent has finished, which can take minutes. Reading a request and keeping
	// an idle connection are bounded.
	srv := &http.Server{Addr: listen, Handler: server.NewHandler(ctrl),
		ReadHeaderTimeout: 10 * time.Second, ReadTimeout: time.Minute, IdleTimeout: 2 * time.Minute}
	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	slog.Info("voidgrid-backup-server listening", "addr", listen, "version", version.Version)

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
