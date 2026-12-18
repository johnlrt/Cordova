package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"github.com/johnlrt/deliciouscow/server/internal/auth"
	"github.com/johnlrt/deliciouscow/server/internal/tokenizer"
)

func getenv(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func main() {
	addr := getenv("ADDR", ":8090")
	secret, err := auth.ReadSecretEnv("TOKENIZER_SECRET")
	if err != nil {
		log.Fatalf("read TOKENIZER_SECRET: %v", err)
	}
	devMode := os.Getenv("DEV_MODE") == "1"
	catalogVer := getenv("CATALOG_VERSION", "00000000-0000-4000-8000-000000000001")
	if u, perr := uuid.Parse(strings.TrimSpace(catalogVer)); perr != nil || u.Version() != 4 {
		log.Fatalf("CATALOG_VERSION must be a valid UUIDv4, got %q", catalogVer)
	}

	if !devMode && secret == "" {
		log.Fatal("TOKENIZER_SECRET is required outside DEV_MODE=1")
	}

	llamaBin := os.Getenv("LLAMA_SERVER_BIN")
	modelsConfigPath := os.Getenv("TOKENIZER_MODELS_CONFIG")

	var backend tokenizer.ServerBackend
	var mgr *tokenizer.LlamaTokenizerManager

	if llamaBin != "" {
		var specs []tokenizer.ManagedModelSpec
		var err error
		if modelsConfigPath != "" {
			specs, err = tokenizer.LoadManagerModelsFile(modelsConfigPath)
			if err != nil {
				log.Fatalf("load TOKENIZER_MODELS_CONFIG: %v", err)
			}
		} else {
			ctxTok := 8192
			if s := os.Getenv("LLAMA_CONTEXT_TOKENS"); s != "" {
				if n, perr := strconv.Atoi(s); perr == nil && n > 0 {
					ctxTok = n
				}
			}
			specs = []tokenizer.ManagedModelSpec{{
				ModelID:         getenv("LLAMA_MODEL_ID", "cordova-chat-small-v1"),
				GGUFPath:        os.Getenv("LLAMA_MODEL_PATH"),
				ArtifactSHA256:  os.Getenv("LLAMA_ARTIFACT_SHA256"),
				TokenizerSHA256: os.Getenv("LLAMA_TOKENIZER_SHA256"),
				TemplateSHA256:  os.Getenv("LLAMA_TEMPLATE_SHA256"),
				ContextTokens:   ctxTok,
				AddBOS:          os.Getenv("LLAMA_ADD_BOS") != "0",
			}}
		}
		mgr, err = tokenizer.NewLlamaTokenizerManager(context.Background(), tokenizer.ManagerConfig{
			LlamaBin:       llamaBin,
			CatalogVersion: catalogVer,
			Models:         specs,
		})
		if err != nil {
			log.Fatalf("initialize llama tokenizer manager: %v", err)
		}
		backend = mgr
	} else {
		if !devMode {
			log.Fatal("LLAMA_SERVER_BIN is required outside DEV_MODE=1")
		}
		cat := tokenizer.DefaultCatalog()
		names := make([]string, 0, len(cat))
		for _, m := range cat {
			names = append(names, m.ID)
		}
		log.Println("WARNING: cordova-tokenizer running SimpleEstimator fallback in DEV_MODE=1 (non-billable)")
		backend = &tokenizer.DevFallbackBackend{
			CatalogVer: catalogVer,
			Models:     names,
		}
	}

	srv := &http.Server{
		Addr:              addr,
		Handler:           tokenizer.NewHTTPHandler(backend, secret),
		ReadHeaderTimeout: 5 * time.Second,
	}

	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
		<-sigCh
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		if mgr != nil {
			_ = mgr.Close()
		}
	}()

	log.Printf("cordova-tokenizer listening on %s (dev=%v)", strings.NewReplacer("\r", "", "\n", "").Replace(addr), devMode) // #nosec G706 -- operator startup env config sanitized
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		if mgr != nil {
			_ = mgr.Close()
		}
		log.Fatal(err)
	}
	<-shutdownDone
}
