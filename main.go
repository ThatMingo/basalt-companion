package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/ThatMingo/basalt-companion/internal/engine"
	"github.com/ThatMingo/basalt-companion/internal/releases"
	"github.com/ThatMingo/basalt-companion/internal/selfupdate"
	"github.com/ThatMingo/basalt-companion/internal/server"
)

// Overridden at build time via -ldflags="-X main.version=vX.Y.Z".
var version = "dev"

func main() {
	if len(os.Args) >= 2 && !strings.HasPrefix(os.Args[1], "-") {
		switch os.Args[1] {
		case "serve":
			runServe(os.Args[2:])
		case "install":
			runInstall(os.Args[2:])
		case "update":
			runUpdate()
		case "uninstall":
			runUninstall()
		case "version", "-v", "--version":
			fmt.Println("basalt-companion", version)
		case "help", "-h", "--help":
			printUsage()
		default:
			fmt.Fprintf(os.Stderr, "Unknown command: %s\n\n", os.Args[1])
			printUsage()
			os.Exit(2)
		}
		return
	}
	runServe(os.Args[1:])
}

func printUsage() {
	fmt.Printf(`basalt-companion %s — simple LAN control plane for Basalt-Ada

Usage:
  basalt-companion [serve] [flags]   Run the web control plane (default: :8055)
  basalt-companion install [flags]   Install & enable systemd --user service
  basalt-companion update            Update binary from GitHub Releases & restart
  basalt-companion uninstall         Stop & remove systemd --user service + binary
  basalt-companion version           Print version

All Basalt-Ada paths (install root, config, api-key, systemd unit) are auto-discovered.
`, version)
}

type serveFlags struct {
	listen      string
	installRoot string
	configPath  string
	modelsDir   string
	apiKeyFile  string
	basaltURL   string
	serviceUnit string
}

func parseServeFlags(args []string) serveFlags {
	fs := flag.NewFlagSet("serve", flag.ExitOnError)
	var f serveFlags
	fs.StringVar(&f.listen, "listen", ":8055", "listen address (e.g. :8055 or 127.0.0.1:8055)")
	fs.StringVar(&f.installRoot, "install-root", "", "Basalt-Ada install root (auto-discovered)")
	fs.StringVar(&f.configPath, "config", "", "path to basalt_config.json (auto-discovered)")
	fs.StringVar(&f.modelsDir, "models-dir", "", "optional models directory override")
	fs.StringVar(&f.apiKeyFile, "api-key-file", "", "optional Basalt-Ada api-key file (auto-discovered)")
	fs.StringVar(&f.basaltURL, "basalt-url", "", "optional Basalt-Ada HTTP URL override")
	fs.StringVar(&f.serviceUnit, "service", "basalt.service", "Basalt-Ada systemd unit name")
	_ = fs.Parse(args)
	return f
}

func discoverPaths(f serveFlags) (installRoot, configPath, apiKeyFile, stateDir string, unit engine.DiscoveredUnit) {
	home, _ := os.UserHomeDir()
	unit = engine.Detect(f.serviceUnit)

	installRoot = strings.TrimSpace(f.installRoot)
	if installRoot == "" {
		installRoot = unit.InstallRoot
	}
	if installRoot == "" && home != "" {
		for _, cand := range []string{
			filepath.Join(home, "basalt"),
			filepath.Join(home, ".local", "share", "basalt-ada"),
		} {
			if info, err := os.Stat(cand); err == nil && info.IsDir() {
				installRoot = cand
				break
			}
		}
		if installRoot == "" {
			installRoot = filepath.Join(home, "basalt")
		}
	}

	configPath = strings.TrimSpace(f.configPath)
	if configPath == "" {
		configPath = unit.ConfigPath
	}
	if configPath == "" && installRoot != "" {
		configPath = filepath.Join(installRoot, "basalt_config.json")
	}

	apiKeyFile = strings.TrimSpace(f.apiKeyFile)
	if apiKeyFile == "" {
		apiKeyFile = unit.APIKeyFile
	}
	if apiKeyFile == "" && installRoot != "" {
		cand := filepath.Join(installRoot, "api-key")
		if info, err := os.Stat(cand); err == nil && !info.IsDir() {
			apiKeyFile = cand
		}
	}

	stateDir = os.Getenv("XDG_STATE_HOME")
	if stateDir == "" && home != "" {
		stateDir = filepath.Join(home, ".local", "state")
	}
	if stateDir != "" {
		stateDir = filepath.Join(stateDir, "basalt-companion")
	}
	return installRoot, configPath, apiKeyFile, stateDir, unit
}

func runServe(args []string) {
	f := parseServeFlags(args)
	installRoot, configPath, apiKeyFile, stateDir, unit := discoverPaths(f)

	relMgr := releases.NewManager(installRoot, configPath)
	ctrl := &engine.Systemd{User: unit.User, Unit: unit.Unit}

	srv := server.New(server.Options{
		Version:     version,
		InstallRoot: installRoot,
		ConfigPath:  configPath,
		ModelsDir:   f.modelsDir,
		StateDir:    stateDir,
		BasaltURL:   f.basaltURL,
		APIKeyFile:  apiKeyFile,
		Engine:      ctrl,
		Releases:    relMgr,
		SelfUpdate:  selfupdate.New(version),
	})

	httpSrv := &http.Server{
		Addr:              f.listen,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
		WriteTimeout:      0, // SSE streams & long model loads manage their own timeouts
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	go func() {
		<-ctx.Done()
		log.Println("Shutting down basalt-companion…")
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(shutCtx)
	}()

	scope := "system"
	if unit.User {
		scope = "user"
	}
	log.Printf("basalt-companion %s listening on %s (unit=%s [%s], root=%s, config=%s)",
		version, f.listen, unit.Unit, scope, installRoot, configPath)
	if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatal(err)
	}
}

func runInstall(args []string) {
	f := parseServeFlags(args)
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		log.Fatal("Cannot determine $HOME")
	}
	exe, err := os.Executable()
	if err != nil {
		log.Fatal(err)
	}
	exe, _ = filepath.EvalSymlinks(exe)

	binDir := filepath.Join(home, ".local", "bin")
	targetBin := filepath.Join(binDir, "basalt-companion")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		log.Fatal(err)
	}
	if exe != targetBin {
		data, err := os.ReadFile(exe)
		if err != nil {
			log.Fatal(err)
		}
		tmp := targetBin + ".new"
		if err := os.WriteFile(tmp, data, 0o755); err != nil {
			log.Fatal(err)
		}
		if err := os.Rename(tmp, targetBin); err != nil {
			log.Fatal(err)
		}
		fmt.Printf("Installed binary -> %s\n", targetBin)
	}

	execArgs := []string{targetBin, "serve"}
	if f.listen != ":8055" {
		execArgs = append(execArgs, "-listen", f.listen)
	}
	if f.installRoot != "" {
		execArgs = append(execArgs, "-install-root", f.installRoot)
	}
	if f.configPath != "" {
		execArgs = append(execArgs, "-config", f.configPath)
	}
	if f.modelsDir != "" {
		execArgs = append(execArgs, "-models-dir", f.modelsDir)
	}
	if f.apiKeyFile != "" {
		execArgs = append(execArgs, "-api-key-file", f.apiKeyFile)
	}
	if f.serviceUnit != "" && f.serviceUnit != "basalt.service" {
		execArgs = append(execArgs, "-service", f.serviceUnit)
	}

	unitDir := filepath.Join(home, ".config", "systemd", "user")
	if err := os.MkdirAll(unitDir, 0o755); err != nil {
		log.Fatal(err)
	}
	unitPath := filepath.Join(unitDir, "basalt-companion.service")
	unitContent := fmt.Sprintf(`[Unit]
Description=Basalt Companion (LAN Control Plane)
After=network-online.target

[Service]
Type=simple
Environment=PATH=%%h/.local/bin:/usr/local/bin:/usr/bin:/bin
ExecStart=%s
Restart=on-failure
RestartSec=3

[Install]
WantedBy=default.target
`, strings.Join(execArgs, " "))

	if err := os.WriteFile(unitPath, []byte(unitContent), 0o644); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("Wrote systemd user unit -> %s\n", unitPath)

	for _, cmdArgs := range [][]string{
		{"--user", "daemon-reload"},
		{"--user", "enable", "--now", "basalt-companion.service"},
		{"--user", "restart", "basalt-companion.service"},
	} {
		out, err := exec.Command("systemctl", cmdArgs...).CombinedOutput()
		if err != nil {
			log.Fatalf("systemctl %s failed: %s (%v)", strings.Join(cmdArgs, " "), strings.TrimSpace(string(out)), err)
		}
	}

	// Best-effort enable-linger so service starts at boot.
	if u, err := user.Current(); err == nil && u.Username != "" {
		_ = exec.Command("loginctl", "enable-linger", u.Username).Run()
	}

	_, configPath, apiKeyFile, _, detected := discoverPaths(f)
	fmt.Printf("\nBasalt Companion %s is running on %s\n", version, f.listen)
	fmt.Printf("  Basalt config: %s\n", configPath)
	if apiKeyFile != "" {
		fmt.Printf("  API key file:  %s\n", apiKeyFile)
	}

	if !detected.User {
		uName := "basalt"
		if u, err := user.Current(); err == nil && u.Username != "" {
			uName = u.Username
		}
		fmt.Printf(`
Note: %s is a system service. To let Basalt Companion start/stop/restart it without a password prompt, run once:

sudo tee /etc/polkit-1/rules.d/50-basalt-companion.rules <<'EOF'
polkit.addRule(function(action, subject) {
  if (action.id == "org.freedesktop.systemd1.manage-units" &&
      action.lookup("unit") == "%s" &&
      subject.user == "%s") {
    return polkit.Result.YES;
  }
});
EOF
`, detected.Unit, detected.Unit, uName)
	}
}

func runUpdate() {
	u := selfupdate.New(version)
	ctx := context.Background()
	st, err := u.Check(ctx)
	if err != nil {
		log.Fatalf("Update check failed: %v", err)
	}
	if !st.UpdateReady {
		fmt.Printf("Already up to date (%s).\n", version)
		return
	}
	fmt.Printf("Updating basalt-companion %s -> %s…\n", version, st.Latest.Tag)
	rel, err := u.Apply(ctx, "")
	if err != nil {
		log.Fatalf("Update failed: %v", err)
	}
	fmt.Printf("Installed %s.\n", rel.Tag)
	if err := exec.Command("systemctl", "--user", "restart", "basalt-companion.service").Run(); err == nil {
		fmt.Println("Restarted basalt-companion.service.")
	}
}

func runUninstall() {
	home, _ := os.UserHomeDir()
	_ = exec.Command("systemctl", "--user", "disable", "--now", "basalt-companion.service").Run()
	if home != "" {
		unitPath := filepath.Join(home, ".config", "systemd", "user", "basalt-companion.service")
		_ = os.Remove(unitPath)
		_ = exec.Command("systemctl", "--user", "daemon-reload").Run()
		binPath := filepath.Join(home, ".local", "bin", "basalt-companion")
		_ = os.Remove(binPath)
	}
	fmt.Println("Basalt Companion uninstalled.")
}
