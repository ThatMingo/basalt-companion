package main

import (
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ThatMingo/basalt-companion/internal/auth"
	"github.com/ThatMingo/basalt-companion/internal/engine"
	"github.com/ThatMingo/basalt-companion/internal/releases"
	"github.com/ThatMingo/basalt-companion/internal/server"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "hash" {
		b, err := io.ReadAll(io.LimitReader(os.Stdin, 1026))
		if err != nil {
			log.Fatal(err)
		}
		p := strings.TrimSuffix(string(b), "\n")
		p = strings.TrimSuffix(p, "\r")
		hashed, err := auth.HashPassword(p)
		if err != nil {
			log.Fatal("Provide one password of 10 to 1024 characters on stdin")
		}
		fmt.Println(hashed)
		return
	}

	home, _ := os.UserHomeDir()
	defaultInstall := defaultInstallRoot(home)
	defaultState := os.Getenv("XDG_STATE_HOME")
	if defaultState == "" && home != "" {
		defaultState = filepath.Join(home, ".local", "state")
	}
	if defaultState != "" {
		defaultState = filepath.Join(defaultState, "basalt-companion")
	}

	listen := flag.String("listen", "127.0.0.1:8055", "listen address (IP:PORT)")
	privateHTTP := flag.Bool("private-http", false, "allow plain HTTP from loopback and RFC1918/ULA private addresses only")
	cert := flag.String("cert", "", "TLS certificate path")
	key := flag.String("key", "", "TLS private key path")
	passFile := flag.String("password", "password.hash", "path to Argon2id password hash file (0600 recommended)")
	installRoot := flag.String("install-root", defaultInstall, "Basalt-Ada install root containing current symlink and release folders")
	configPath := flag.String("config", "", "path to basalt_config.json (defaults to <install-root>/basalt_config.json)")
	modelsDir := flag.String("models-dir", "", "optional models directory override (inferred from config or <install-root>/models)")
	basaltURL := flag.String("basalt-url", "", "optional Basalt-Ada HTTP URL override (auto-derived from basalt_config.json when empty)")
	apiKeyFile := flag.String("basalt-api-key-file", "", "optional path to Basalt-Ada --api-key-file (0600)")
	adapterMode := flag.String("adapter", "auto", "engine adapter: auto, systemd-system, systemd-user, or managed")
	serviceUnit := flag.String("service", "basalt.service", "systemd unit name for systemd adapters")
	stateDir := flag.String("state-dir", defaultState, "companion state directory (converter repo clone, temp staging)")
	flag.Parse()

	if os.Geteuid() == 0 {
		log.Fatal("Refusing to run as root; run as the unprivileged Basalt-Ada owner")
	}

	host, _, err := net.SplitHostPort(*listen)
	if err != nil {
		log.Fatalf("Invalid -listen address %q: %v", *listen, err)
	}
	ip := net.ParseIP(host)
	isLoopback := ip != nil && ip.IsLoopback()
	if (*cert == "") != (*key == "") {
		log.Fatal("Provide both -cert and -key for TLS")
	}
	if !isLoopback && *cert == "" && !*privateHTTP {
		log.Fatal("Non-loopback -listen requires either -private-http (LAN/private IPs only) or both -cert and -key")
	}

	hashBytes, err := os.ReadFile(*passFile)
	if err != nil {
		log.Fatalf("Cannot read password hash %q: %v (generate one with: basalt-companion hash)", *passFile, err)
	}
	permWarn := auth.CheckHashFilePermissions(*passFile)
	if permWarn != "" {
		log.Printf("WARNING: %s", permWarn)
	}

	cfgFile := strings.TrimSpace(*configPath)
	if cfgFile == "" && *installRoot != "" {
		cfgFile = filepath.Join(*installRoot, "basalt_config.json")
	}

	relMgr := releases.NewManager(*installRoot, cfgFile)
	adapter := engine.AutoSelect(
		*adapterMode,
		*serviceUnit,
		relMgr.CurrentBinary,
		func() string {
			if *installRoot != "" {
				return filepath.Join(*installRoot, "current")
			}
			return ""
		},
		cfgFile,
		*apiKeyFile,
	)

	srv := server.New(server.Options{
		Auth:        auth.NewStore(string(hashBytes)),
		InstallRoot: *installRoot,
		ConfigPath:  cfgFile,
		ModelsDir:   *modelsDir,
		StateDir:    *stateDir,
		BasaltURL:   *basaltURL,
		APIKeyFile:  *apiKeyFile,
		Adapter:     adapter,
		Releases:    relMgr,
		StartupWarn: permWarn,
	})

	var handler http.Handler = srv.Handler()
	if *privateHTTP && *cert == "" {
		handler = auth.PrivateOnly(handler)
	}

	httpSrv := http.Server{
		Addr:              *listen,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
		WriteTimeout:      0, // SSE streams and long load/convert requests manage their own timeouts
	}

	log.Printf("basalt-companion listening on %s (adapter=%s, config=%s)", *listen, adapter.Name(), cfgFile)
	if *cert != "" {
		log.Fatal(httpSrv.ListenAndServeTLS(*cert, *key))
	}
	log.Fatal(httpSrv.ListenAndServe())
}

func defaultInstallRoot(home string) string {
	if home == "" {
		return "."
	}
	for _, cand := range []string{
		filepath.Join(home, "basalt"),
		filepath.Join(home, ".local", "share", "basalt-ada"),
	} {
		if info, err := os.Stat(cand); err == nil && info.IsDir() {
			return cand
		}
	}
	return filepath.Join(home, "basalt")
}
