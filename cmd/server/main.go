package main

import (
	"log"
	"net"
	"os"
	"os/signal"
	"syscall"
	"time"

	"barelymetal/internal/files"
	"barelymetal/internal/httpapi"
	"barelymetal/internal/search"
	"barelymetal/internal/store"
)

func main() {
	dataDir := os.Getenv("DATA_DIR")
	if dataDir == "" {
		dataDir = "/data"
	}
	listenAddr := os.Getenv("LISTEN_ADDR")
	if listenAddr == "" {
		listenAddr = ":8080"
	}

	// Boot sequence BEFORE accepting traffic: WAL replay, FTS index, QueryEngine, PackStore.
	st, err := store.Open(dataDir)
	if err != nil {
		log.Fatalf("store.Open(%q): %v", dataDir, err)
	}

	fts, err := search.NewFTSEngine(st)
	if err != nil {
		_ = st.Close()
		log.Fatalf("search.NewFTSEngine: %v", err)
	}

	qe := search.NewQueryEngine(st, fts)

	fs, err := files.Open(dataDir)
	if err != nil {
		_ = st.Close()
		log.Fatalf("files.Open(%q): %v", dataDir, err)
	}

	srv := httpapi.NewServer(st, fts, qe, fs)
	srv.SetReady(true)

	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		_ = fs.Close()
		_ = st.Close()
		log.Fatalf("net.Listen(%q): %v", listenAddr, err)
	}

	serveErrCh := make(chan error, 1)
	go func() {
		serveErrCh <- srv.Serve(ln)
	}()

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)

	exitCode := 0
	select {
	case <-sigCh:
		srv.SetReady(false)
		if err := srv.Shutdown(5 * time.Second); err != nil {
			log.Printf("http shutdown: %v", err)
		}
	case err := <-serveErrCh:
		if err != nil {
			log.Printf("http serve: %v", err)
			exitCode = 1
		}
	}

	if err := fs.Close(); err != nil {
		log.Printf("files.Close: %v", err)
	}
	if err := st.Close(); err != nil {
		log.Printf("store.Close: %v", err)
	}
	os.Exit(exitCode)
}
