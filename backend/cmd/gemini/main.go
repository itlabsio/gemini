// Command gemini — единый бинарь СРК Gemini.
//
//	gemini serve      запуск HTTP-сервера головы (по умолчанию)
//	gemini migrate    применить миграции своей БД метаданных и выйти
//	gemini dump       выполнить дамп (исполняется внутри k8s Job)
//	gemini restore    выполнить restore (исполняется внутри k8s Job)
package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/itlabsio/gemini/backend/internal/api"
	"github.com/itlabsio/gemini/backend/internal/auth"
	"github.com/itlabsio/gemini/backend/internal/config"
	"github.com/itlabsio/gemini/backend/internal/db"
	"github.com/itlabsio/gemini/backend/internal/jobrunner"
	"github.com/itlabsio/gemini/backend/internal/k8s"
	"github.com/itlabsio/gemini/backend/internal/model"
	"github.com/itlabsio/gemini/backend/internal/notify"
	"github.com/itlabsio/gemini/backend/internal/operator"
	"github.com/itlabsio/gemini/backend/internal/peer"
	"github.com/itlabsio/gemini/backend/internal/secretcrypto"
	"github.com/itlabsio/gemini/backend/internal/storage"
	"github.com/itlabsio/gemini/backend/internal/store"
	"github.com/itlabsio/gemini/backend/internal/vault"
)

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)

	cmd := "serve"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}

	switch cmd {
	case "dump", "restore":
		// SIGTERM (CancelRun удаляет Job) отменяет ctx: restore успевает откатить
		// recreate, пока под не прибит SIGKILL.
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		if err := jobrunner.Run(ctx, cmd); err != nil {
			log.Fatalf("%s: %v", cmd, err)
		}
		return
	case "migrate":
		runMigrate()
		return
	case "serve":
		runServe()
	default:
		log.Fatalf("unknown command %q (want serve|migrate|dump|restore)", cmd)
	}
}

func runMigrate() {
	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	ctx := context.Background()
	pool, err := db.Connect(ctx, cfg.OwnDatabaseDSN)
	if err != nil {
		log.Fatalf("db: %v", err)
	}
	defer pool.Close()
	if err := db.Migrate(ctx, pool); err != nil {
		log.Fatalf("migrate: %v", err)
	}
	log.Println("migrations complete")
}

func runServe() {
	cfg, err := config.Load()
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	log.Printf("gemini: starting as %s head", cfg.Role)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	pool, err := db.Connect(ctx, cfg.OwnDatabaseDSN)
	if err != nil {
		log.Fatalf("db: %v", err)
	}
	defer pool.Close()

	// Миграции сознательно НЕ применяются на старте serve — их накатывает
	// отдельный `gemini migrate` (Helm hook Job; локально — вручную).
	if err := db.EnsureMigrated(ctx, pool); err != nil {
		log.Fatalf("db: %v (run `gemini migrate` first)", err)
	}

	box, err := secretcrypto.New(cfg.SecretEncryptionKey)
	if err != nil {
		log.Fatalf("secretcrypto: %v", err)
	}
	st := store.New(pool, box)

	// Ключ головы (Ed25519): Source подписывает им дампы, Target'ы проверяют
	// запиненным публичным ключом. Генерится один раз, дальше живёт в БД.
	if pub, err := st.EnsureHeadIdentity(ctx); err != nil {
		log.Fatalf("head identity: %v", err)
	} else {
		log.Printf("gemini: head public key %s", base64.StdEncoding.EncodeToString(pub))
	}

	verifier, err := auth.NewVerifier(ctx, cfg.OIDC)
	if err != nil {
		log.Fatalf("oidc: %v", err)
	}

	var vc *vault.Client
	if cfg.Vault.Enabled {
		if vc, err = vault.New(cfg.Vault); err != nil {
			log.Fatalf("vault: %v", err)
		}
	}

	// Бакет из env (Helm values.s3) — встроенный; остальные добавляются из UI.
	// Дампы заливаются во все включённые (fan-out).
	var builtIn *model.S3Bucket
	if cfg.S3.Bucket != "" && cfg.S3.AccessKey != "" {
		name := cfg.S3.Name
		if name == "" {
			name = cfg.S3.Bucket
		}
		builtIn = &model.S3Bucket{
			Name: name, Endpoint: cfg.S3.Endpoint, Region: cfg.S3.Region, Bucket: cfg.S3.Bucket,
			AccessKeyID: cfg.S3.AccessKey, SecretAccessKey: cfg.S3.SecretKey,
			PathStyle: cfg.S3.UsePathStyle, UseSSL: cfg.S3.UseSSL, Downloadable: cfg.S3.Downloadable,
		}
	} else {
		log.Printf("gemini: S3 not configured in env — only buckets added in UI will be used")
	}
	sc := storage.NewPool(builtIn, st.EnabledS3Buckets)

	var kc *k8s.Client
	if kc, err = k8s.New(cfg.K8sNamespace, string(cfg.Role)); err != nil {
		log.Printf("gemini: kubernetes client unavailable (%v) — job orchestration disabled", err)
		kc = nil
	} else if err := kc.ResolveOwner(ctx, cfg.JobOwnerDeployment); err != nil {
		log.Printf("gemini: %v — job'ы без ownerReference/imagePullSecrets", err)
	} else {
		st.SetOwnerHead(kc.OwnerUID())
	}

	nt := notify.New()
	peerClient := peer.NewClient(cfg.PeerRetry, string(cfg.Role))
	peerVerifier := peer.NewVerifier(cfg.PeerRetry.ClockSkew, cfg.PeerRole(), st.ActivePairingSecrets)

	op := operator.New(cfg, st, kc, vc, sc, nt, peerClient)

	router := api.NewRouter(api.Deps{
		Cfg:          cfg,
		Store:        st,
		Operator:     op,
		Verifier:     verifier,
		PeerVerifier: peerVerifier,
		Peer:         peerClient,
		Vault:        vc,
		Storage:      sc,
		Notifier:     nt,
		Ready: func() error {
			c, cc := context.WithTimeout(context.Background(), 2*time.Second)
			defer cc()
			if err := pool.Ping(c); err != nil {
				return fmt.Errorf("db: %w", err)
			}
			return nil
		},
	})

	// Фоновые компоненты. API обслуживают все реплики, а циклы, которые меняют
	// прогоны и объекты в кластере, — только лидер (k8s Lease): две реплики
	// дважды «усыновляли» бы один scheduled-Job и дублировали webhook'и.
	background := func(ctx context.Context) {
		var wg sync.WaitGroup
		spawn := func(f func(context.Context)) { wg.Go(func() { f(ctx) }) }
		spawn(op.Watch)
		spawn(op.RunTemplateReconciler) // CronJob-шаблоны + секреты кред (dump/restore)
		spawn(op.RunRetention)          // сроки хранения аудита и истории прогонов
		spawn(op.RunDependencyChecks)   // доступность S3 и Vault — в лог
		spawn(op.RunSizeRefresh)        // размеры баз раз в сутки
		if cfg.IsTarget() {
			spawn(op.RunPoller)
		}
		if cfg.IsSource() {
			spawn(op.RunSignatureRetry)
			spawn(op.RunInstanceMetaSync) // <инстанс>/meta.json для оффлайн-пары Target'а
		}
		wg.Wait()
	}
	if kc != nil {
		go kc.RunAsLeader(ctx, leaseName(cfg), leaseIdentity(), background)
	} else {
		go background(ctx) // локальный запуск без кластера — выбирать лидера не среди кого
	}

	srv := &http.Server{
		Addr:    cfg.ListenAddr,
		Handler: router,
		// ReadHeaderTimeout спасал только от медленных заголовков — медленное тело
		// держало соединение бесконечно. WriteTimeout с запасом: самый долгий
		// хендлер — discovery (20с внутренний ctx) и pairing/init (15с к пиру).
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      120 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	go func() {
		log.Printf("gemini: listening on %s", cfg.ListenAddr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("http: %v", err)
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	sig := <-quit
	log.Printf("gemini: received %v, shutting down", sig)

	shutdownCtx, sc2 := context.WithTimeout(context.Background(), 15*time.Second)
	defer sc2()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Printf("http shutdown: %v", err)
	}
	cancel()
	log.Println("gemini: bye")
}

// leaseName — имя Lease для выбора лидера: своё у каждого релиза (Source и
// Target живут в одном namespace), общее у всех реплик релиза.
func leaseName(cfg *config.Config) string {
	if cfg.JobOwnerDeployment != "" {
		return cfg.JobOwnerDeployment + "-leader"
	}
	return "gemini-" + string(cfg.Role) + "-leader"
}

// leaseIdentity — кто держит аренду: имя пода (в k8s hostname = имя пода).
func leaseIdentity() string {
	if h, err := os.Hostname(); err == nil && h != "" {
		return h
	}
	return fmt.Sprintf("gemini-%d", os.Getpid())
}
