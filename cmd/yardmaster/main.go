// Command yardmaster runs the web UI, API and SDK-backed gateway.
//
// Subcommands:
//
//	serve           run YardMaster (the default)
//	reset-password  set a new admin password (run with docker exec)
//	selftest        exercise the embedded Switchyard guest
//	healthcheck     exit 0 if YardMaster answers on its HTTP port (for Docker)
package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/term"

	"yardmaster/internal/audit"
	"yardmaster/internal/auth"
	"yardmaster/internal/httpapi"
	"yardmaster/internal/metrics"
	"yardmaster/internal/routing"
	"yardmaster/internal/secrets"
	"yardmaster/internal/settings"
	"yardmaster/internal/store"
	"yardmaster/internal/tlsca"
	"yardmaster/internal/usage"
)

var version = "dev"
var switchyardVersion = "dev"

func main() {
	cmd := "serve"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	var err error
	switch cmd {
	case "serve":
		err = serve()
	case "reset-password":
		err = resetPassword()
	case "healthcheck":
		err = healthcheck()
	case "selftest":
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		err = routing.SelfTest(ctx)
		cancel()
	case "version", "--version":
		fmt.Println("yardmaster", version, "switchyard", switchyardVersion)
	default:
		err = fmt.Errorf("unknown command %q (want serve, reset-password, healthcheck, selftest or version)", cmd)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "yardmaster:", err)
		os.Exit(1)
	}
}

func serve() error {
	// Everything YardMaster writes (database, keys, certificates, configs) is for the
	// container user only.
	syscall.Umask(0o077)
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stdout, nil)))
	cfg, err := settings.Load()
	if err != nil {
		return err
	}
	cfg.SwitchyardVersion = switchyardVersion
	for _, dir := range []string{cfg.DataDir, cfg.ConfigDir()} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("creating %s: %w (is /data writable by UID %d?)", dir, err, os.Getuid())
		}
	}
	db, err := store.Open(cfg.DBPath())
	if err != nil {
		return err
	}
	defer db.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	keys, err := secrets.Open(cfg.SecretsDir(), cfg.SecretKey)
	if err != nil {
		return err
	}
	if !keys.Encrypted() {
		slog.Warn("provider keys set in the UI are stored unencrypted (file mode 0600); set YARDMASTER_SECRET_KEY to encrypt them")
	}
	authSvc := auth.New(db)
	auditLog := audit.New(db)
	certs, err := tlsca.Open(cfg.TLSDir())
	if err != nil {
		return err
	}

	router, err := routing.OpenRegistry(cfg.ConfigDir(), keys, cfg.TypeSafeURL)
	if err != nil {
		if router == nil {
			return err
		}
		slog.Warn("router is unconfigured", "error", err)
	}
	defer router.Close()
	prices, err := usage.NewPrices(ctx, db)
	if err != nil {
		return err
	}
	ledger := usage.NewLedger(db, prices)
	sampler := metrics.NewSampler()

	srv := httpapi.New(httpapi.Deps{
		Settings: cfg, Version: version, DB: db, Auth: authSvc, Audit: auditLog, Keys: keys,
		Router: router, Ledger: ledger, Prices: prices, Metrics: sampler, TLS: certs,
	})
	if err := firstAdmin(ctx, cfg, authSvc, auditLog, srv); err != nil {
		return err
	}
	srv.SeedHTTPSName(ctx)
	if fp := certs.Fingerprint(); fp != "" {
		slog.Info("TLS certificate", "mode", certs.Mode(), "sha256", fp)
	}

	var wg sync.WaitGroup
	run := func(f func(context.Context)) {
		wg.Add(1)
		go func() { defer wg.Done(); f(ctx) }()
	}
	ledgerCtx, finishLedger := context.WithCancel(context.WithoutCancel(ctx))
	defer finishLedger()
	wg.Add(1)
	go func() {
		defer wg.Done()
		ledger.Run(ledgerCtx)
	}()
	run(sampler.Run)
	run(func(ctx context.Context) { housekeeping(ctx, cfg, db, authSvc, auditLog, ledger, certs) })

	plain := newServer(":"+strconv.Itoa(cfg.HTTPPort), srv.PlainHandler())
	secure := &https{srv: newServer(":"+strconv.Itoa(cfg.HTTPSPort), srv.Handler())}
	secure.srv.TLSConfig = &tls.Config{GetCertificate: certs.GetCertificate, MinVersion: tls.VersionTLS12}
	go func() {
		slog.Info("YardMaster listening", "http", plain.Addr, "version", version)
		if err := plain.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("HTTP server stopped", "err", err)
			stop()
		}
	}()
	// Start serving HTTPS once it's active; checking every few seconds means turning it on
	// in Settings needs no restart.
	run(func(ctx context.Context) {
		t := time.NewTicker(3 * time.Second)
		defer t.Stop()
		for {
			if srv.HTTPSActive(ctx) {
				secure.start()
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	})

	<-ctx.Done()
	slog.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout+10*time.Second)
	defer cancel()
	if err := plain.Shutdown(shutdownCtx); err != nil {
		_ = plain.Close()
	}
	if err := secure.srv.Shutdown(shutdownCtx); err != nil {
		_ = secure.srv.Close()
	}
	router.Close()
	finishLedger()
	wg.Wait()
	return nil
}

// newServer sets the timeouts every listener shares. Headers must arrive within 10 s and
// an idle keep-alive connection is closed after 2 minutes. There is deliberately no
// ReadTimeout or WriteTimeout: gateway uploads can be 32 MB and streamed answers run for
// minutes. Request bodies get their own deadline instead (httpx.BodyDeadline).
func newServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
}

// https runs the HTTPS listener once, when HTTPS becomes active.
type https struct {
	srv  *http.Server
	once sync.Once
}

func (h *https) start() {
	h.once.Do(func() {
		go func() {
			slog.Info("HTTPS listening", "addr", h.srv.Addr)
			if err := h.srv.ListenAndServeTLS("", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
				slog.Error("HTTPS server stopped", "err", err)
			}
		}()
	})
}

// firstAdmin creates the admin from YARDMASTER_ADMIN_PASSWORD, or arms the first-run
// screen with a one-time code printed to the log.
func firstAdmin(ctx context.Context, cfg settings.Settings, a *auth.Service, log *audit.Log, srv *httpapi.Server) error {
	if cfg.Auth != settings.AuthBuiltin {
		return nil
	}
	has, err := a.HasAdmin(ctx)
	if err != nil || has {
		return err
	}
	if cfg.AdminPassword != "" {
		if _, err := a.CreateAdmin(ctx, "admin", cfg.AdminPassword); err != nil {
			return fmt.Errorf("YARDMASTER_ADMIN_PASSWORD: %w", err)
		}
		log.Record(ctx, "admin", "", audit.AdminCreated, "from YARDMASTER_ADMIN_PASSWORD")
		slog.Info("admin account created from YARDMASTER_ADMIN_PASSWORD", "username", "admin")
		return nil
	}
	code := strings.ToUpper(auth.TempPassword()[:12])
	code = code[:4] + "-" + code[4:8] + "-" + code[8:]
	srv.SetSetupCode(code)
	fmt.Printf("\n  YardMaster first-run setup code: %s\n  Open the web UI and enter it to create the admin account.\n\n", code)
	return nil
}

// housekeeping prunes old data and renews certificates, once at start and then hourly.
func housekeeping(ctx context.Context, cfg settings.Settings, db *store.DB, a *auth.Service, log *audit.Log, ledger *usage.Ledger, certs *tlsca.Manager) {
	t := time.NewTicker(time.Hour)
	defer t.Stop()
	for {
		a.PruneSessions(ctx)
		if err := ledger.Prune(ctx, cfg.UsageRetentionDays); err != nil {
			slog.Error("pruning usage", "err", err)
		}
		if _, err := log.Prune(ctx, cfg.AuditRetentionDays); err != nil {
			slog.Error("pruning audit log", "err", err)
		}
		if err := certs.RenewIfNeeded(); err != nil {
			slog.Error("renewing the TLS certificate", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// resetPassword sets a new admin password from a terminal (docker exec -it … yardmaster
// reset-password), or from stdin when piped.
func resetPassword() error {
	cfg, err := settings.Load()
	if err != nil {
		return err
	}
	db, err := store.Open(cfg.DBPath())
	if err != nil {
		return err
	}
	defer db.Close()
	var pw string
	if term.IsTerminal(int(os.Stdin.Fd())) {
		fmt.Print("New admin password: ")
		b, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Println()
		if err != nil {
			return err
		}
		fmt.Print("Again: ")
		b2, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Println()
		if err != nil {
			return err
		}
		if string(b) != string(b2) {
			return errors.New("the passwords don't match")
		}
		pw = string(b)
	} else {
		line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		pw = strings.TrimRight(line, "\r\n")
	}
	u, err := auth.New(db).SetAdminPassword(context.Background(), pw)
	if err != nil {
		return err
	}
	audit.New(db).Record(context.Background(), u.Username, "", audit.AdminPasswordReset, "via yardmaster reset-password")
	fmt.Printf("Password for %s changed. Their sessions have been signed out.\n", u.Username)
	return nil
}

// healthcheck is for Docker's HEALTHCHECK: YardMaster itself answers.
func healthcheck() error {
	port := os.Getenv("YARDMASTER_HTTP_PORT")
	if port == "" {
		port = "8080"
	}
	c := http.Client{Timeout: 3 * time.Second}
	resp, err := c.Get("http://" + net.JoinHostPort("127.0.0.1", port) + "/health")
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	return nil
}
