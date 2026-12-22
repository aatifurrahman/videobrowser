package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
)

// Version is injected at build time via -ldflags "-X main.Version=vX.Y.Z".
var Version = "dev"

func main() {
	args := os.Args[1:]
	if len(args) > 0 {
		switch args[0] {
		case "version", "--version", "-v":
			fmt.Println(Version)
			return
		case "index":
			if err := runIndexCmd(args[1:]); err != nil {
				fmt.Fprintf(os.Stderr, "error: %v\n", err)
				os.Exit(1)
			}
			return
		case "serve":
			args = args[1:]
		}
	}
	if err := runServeCmd(args); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func runServeCmd(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	listen := fs.String("listen", envOr("LISTEN", "0.0.0.0:4004"), "bind address:port")
	root := fs.String("root", envOr("ROOT", "/mnt/media"), "media root directory")
	dataDir := fs.String("data-dir", envOr("DATA_DIR", ""), "index/thumbs directory (default: <root>/.videobrowser)")
	keepName := fs.String("keep-name", envOr("KEEP_NAME", defaultKeep), "kept folder name at root")
	rmName := fs.String("removable-name", envOr("REMOVABLE_NAME", defaultRm), "removable folder name at root")
	keepMode := fs.String("keep-mode", envOr("KEEP_MODE", "move"), "move or copy for kept items")
	preserveDirs := fs.Bool("preserve-dirs", envOr("PRESERVE_DIRS", "0") == "1", "preserve subdirectories inside kept/ and removable/ (default: flat)")
	fullHash := fs.Bool("full-hash", envOr("FULL_HASH", "1") != "0", "verify identical candidates with full SHA-256")
	pin := fs.String("pin", envOr("PIN", ""), "optional PIN to lock web UI")
	requireMount := fs.Bool("require-mount", envOr("REQUIRE_MOUNT", "1") != "0", "verify root and data-dir are real mounts under /mnt/")
	if err := fs.Parse(args); err != nil {
		return err
	}

	absRoot, err := filepath.Abs(*root)
	if err != nil {
		return err
	}
	dd := *dataDir
	if dd == "" {
		dd = filepath.Join(absRoot, ".videobrowser")
	} else {
		dd, err = filepath.Abs(dd)
		if err != nil {
			return err
		}
	}

	cfg := Config{
		Listen:        *listen,
		Root:          absRoot,
		DataDir:       dd,
		KeepName:      *keepName,
		RemovableName: *rmName,
		CopyKeep:      *keepMode == "copy",
		PreserveDirs:  *preserveDirs,
		FullHash:      *fullHash,
		PIN:           *pin,
		RequireMount:  *requireMount,
	}

	store := NewStore(cfg.Root, cfg.DataDir, cfg.RequireMount)
	fsm := NewFSManager(store, cfg)
	ddp := NewDeduper(store, fsm)

	if store.IsMounted() {
		if err := store.Load(); err != nil {
			fmt.Fprintf(os.Stderr, "warning: could not load index: %v\n", err)
		}
		fsm.RecoverInterrupted()
		go func() {
			if err := fsm.Scan(true); err != nil {
				fmt.Fprintf(os.Stderr, "initial scan error: %v\n", err)
			}
		}()
	} else {
		fmt.Fprintf(os.Stderr, "warning: %s or %s is not mounted yet; serving status until mounted\n", cfg.Root, cfg.DataDir)
	}

	srv := NewServer(cfg, store, fsm, ddp)
	httpSrv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	sigCh := make(chan os.Signal, 1)
	shutdownDone := make(chan struct{})
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		defer close(shutdownDone)
		<-sigCh
		fmt.Println("Shutting down videobrowser...")
		ddp.Stop()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(ctx)
		if store.IsMounted() {
			if err := store.Flush(); err != nil {
				fmt.Fprintf(os.Stderr, "final index flush error: %v\n", err)
			}
		}
	}()

	layout := "flat"
	if cfg.PreserveDirs {
		layout = "preserve-dirs"
	}
	fmt.Printf("videobrowser %s listening on http://%s\n  root: %s\n  index: %s\n  kept (%s): %s\n  removable (%s): %s\n  PIN: %v\n",
		Version, cfg.Listen, cfg.Root, store.idxPath, layout, fsm.KeepDir(), layout, fsm.RemovableDir(), cfg.PIN != "")

	if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	<-shutdownDone
	return nil
}
