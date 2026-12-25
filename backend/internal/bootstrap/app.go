package bootstrap

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"disk/internal/cache"
	"disk/internal/concurrency"
	"disk/internal/database"
	"disk/internal/handler"
	"disk/internal/middleware"
	"disk/internal/mq"
	"disk/internal/observability"
	"disk/internal/outbox"
	"disk/internal/repository"
	"disk/internal/router"
	"disk/internal/service"
	"disk/internal/storage"
	"disk/internal/storage/grpcstore"
	"disk/pkg/app"
	"disk/pkg/logger"
	"disk/pkg/setting"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

// App 保存应用运行所需的资源，并负责它们的生命周期。
type App struct {
	config        *setting.Config
	router        *gin.Engine
	sqlDB         *sql.DB
	cleanupCancel context.CancelFunc
	cleanupDone   chan struct{}
	cleanupStop   sync.Once
	cleanupErr    error
	storageCloser io.Closer
	redisCloser   io.Closer
	rabbitCloser  io.Closer
	logger        *logger.Logger
}

// New 加载配置、初始化基础设施并组装所有业务依赖。
func New() (*App, error) {
	baseLogger := logger.NewLogger(os.Stdout)

	config, err := setting.LoadConfig()
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}

	db, err := database.OpenMySQL(config.Database)
	if err != nil {
		return nil, err
	}
	sqlDB, err := db.DB()
	if err != nil {
		return nil, fmt.Errorf("get sql database: %w", err)
	}
	var storageCloser io.Closer
	var redisCloser io.Closer
	var rabbitCloser io.Closer
	cleanup := true
	defer func() {
		if cleanup {
			if rabbitCloser != nil {
				_ = rabbitCloser.Close()
			}
			if redisCloser != nil {
				_ = redisCloser.Close()
			}
			if storageCloser != nil {
				_ = storageCloser.Close()
			}
			_ = sqlDB.Close()
		}
	}()

	if err := database.RequireCurrentVersion(context.Background(), sqlDB); err != nil {
		return nil, err
	}

	userRepository := repository.NewUserRepository(db)
	foldersRepository := repository.NewFoldersRepository(db)
	filesRepository := repository.NewFilesRepository(db)
	searchRepository := repository.NewSearchRepository(db)
	cleanupRepository := repository.NewCleanupRepository(db)
	trashRepository := repository.NewTrashRepository(db)
	outboxRepository := repository.NewOutboxRepository(db)

	metrics := observability.Default()
	var redisClient redis.UniversalClient
	if config.Redis.Addr != "" {
		rawRedis := redis.NewClient(&redis.Options{
			Addr:     config.Redis.Addr,
			Password: config.Redis.Password,
			DB:       config.Redis.DB,
		})
		pingCtx, cancelPing := context.WithTimeout(context.Background(), 2*time.Second)
		if pingErr := rawRedis.Ping(pingCtx).Err(); pingErr != nil {
			baseLogger.Errorf("redis %s unavailable at startup, degrading to local guards: %v", config.Redis.Addr, pingErr)
			_ = rawRedis.Close()
		} else {
			redisClient = rawRedis
			redisCloser = rawRedis
			baseLogger.Infof("redis connected: %s (db=%d)", config.Redis.Addr, config.Redis.DB)
		}
		cancelPing()
	}
	var distributedLock *concurrency.DistributedLock
	var uploadConcurrencyGuard *concurrency.UploadConcurrencyGuard
	var quotaGuard *concurrency.QuotaGuard
	if redisClient != nil {
		distributedLock = concurrency.NewDistributedLock(redisClient)
		uploadConcurrencyGuard = concurrency.NewUploadConcurrencyGuard(redisClient, config.Upload.ConcurrentPerUser, config.Upload.ConcurrentGlobal)
		quotaGuard = concurrency.NewQuotaGuard(redisClient)
	}
	metaCache := cache.NewFileMetadataCache(redisClient, metrics)

	var rabbitClient *mq.RabbitClient
	if config.RabbitMQ.URL != "" {
		rc, mqErr := mq.NewRabbitClient(config.RabbitMQ.URL, redisClient, metrics)
		if mqErr != nil {
			baseLogger.Errorf("rabbitmq unavailable at startup, outbox relay will delete directly: %v", mqErr)
		} else {
			rabbitClient = rc
			rabbitCloser = rc
			baseLogger.Info("rabbitmq connected for async storage cleanup")
		}
	}
	objectStorage, storageCloser, err := newObjectStorage(config.Storage)
	if err != nil {
		return nil, fmt.Errorf("create object storage: %w", err)
	}
	if err := requireStorageReady(objectStorage, config.Storage.Backend, config.Storage.GRPCAddress); err != nil {
		return nil, err
	}
	baseLogger.Infof("object storage backend ready: %s", config.Storage.Backend)
	var storageUnavailable atomic.Bool
	localLoginAttempts := middleware.NewLoginAttemptGuard(config.Abuse.LoginFailureLimit, config.Abuse.LoginBlockDuration)
	var loginAttempts handler.LoginAttemptProtector = localLoginAttempts
	if redisClient != nil {
		loginAttempts = concurrency.NewRedisLoginAttemptGuard(redisClient, config.Abuse.LoginFailureLimit, config.Abuse.LoginBlockDuration, localLoginAttempts)
	}
	rootFolderCache := cache.NewRootFolderCache(redisClient)
	foldersRepository.WithRootCache(rootFolderCache)

	jwtService := app.NewJWTService(config.Jwt)
	loginService := service.NewLoginService(userRepository, jwtService)
	registerService := service.NewRegisterService(userRepository, jwtService)
	profileService := service.NewProfileService(userRepository)
	quotaService := service.NewQuotaService(userRepository)
	foldersService := service.NewChildFoldersCreateService(foldersRepository)
	listFoldersService := service.NewListFoldersService(foldersRepository)
	renameFolderService := service.NewRenameFolderService(foldersRepository)
	listFolderChildrenService := service.NewListFolderChildrenService(foldersRepository)
	deleteFolderService := service.NewDeleteFolderService(trashRepository).WithCache(metaCache)
	moveFolderService := service.NewMoveFolderService(foldersRepository)
	folderContentsService := service.NewFolderContentsService(foldersRepository)
	folderPathsService := service.NewFolderPathsService(foldersRepository)
	uploadFileService := service.NewUploadFileService(filesRepository, objectStorage, config.Upload.MaxFileBytes).WithGovernance(quotaGuard, outboxRepository, metrics)
	instantUploadService := service.NewInstantUploadService(filesRepository, objectStorage, redisClient, quotaGuard, metrics)
	listFilesService := service.NewListFilesService(filesRepository)
	downloadFileService := service.NewDownloadFileService(filesRepository, objectStorage).WithCache(metaCache)
	updateFileContentService := service.NewUpdateFileContentService(filesRepository, objectStorage, service.DefaultMaxEditableTextSize).WithCache(metaCache).WithQuotaGuard(quotaGuard)
	fileVersionService := service.NewFileVersionService(filesRepository, objectStorage).WithCache(metaCache).WithQuotaGuard(quotaGuard)
	deleteFileService := service.NewDeleteFileService(trashRepository).WithCache(metaCache)
	renameFileService := service.NewRenameFileService(filesRepository).WithCache(metaCache)
	moveFileService := service.NewMoveFileService(filesRepository).WithCache(metaCache)
	searchService := service.NewSearchService(searchRepository)
	trashService := service.NewTrashService(trashRepository, objectStorage).WithAsyncOutbox(true).WithDistributedLock(distributedLock).WithQuotaGuard(quotaGuard)
	orphanCleanupService := service.NewOrphanCleanupService(
		cleanupRepository,
		objectStorage,
		config.Storage.OrphanGrace,
		config.Storage.CleanupBatch,
	).WithDistributedLock(distributedLock, "disk:job:lock:orphan_sweep", 10*time.Minute)

	handlers := router.Handlers{
		Login:                  handler.NewLoginHandler(loginService, baseLogger, loginAttempts),
		Register:               handler.NewRegisterHandler(registerService, baseLogger),
		Profile:                handler.NewProfileHandler(profileService, baseLogger),
		Quota:                  handler.NewQuotaHandler(quotaService, baseLogger),
		Folders:                handler.NewChildFoldersCreateHandler(foldersService, baseLogger),
		ListFolders:            handler.NewListFoldersHandler(listFoldersService, baseLogger),
		Rename:                 handler.NewRenameFolderHandler(renameFolderService, baseLogger),
		Children:               handler.NewListFolderChildrenHandler(listFolderChildrenService, baseLogger),
		Delete:                 handler.NewDeleteFolderHandler(deleteFolderService, baseLogger),
		Move:                   handler.NewMoveFolderHandler(moveFolderService, baseLogger),
		Contents:               handler.NewFolderContentsHandler(folderContentsService, baseLogger),
		FolderPaths:            handler.NewFolderPathsHandler(folderPathsService, baseLogger),
		UploadFile:             handler.NewUploadFileHandler(uploadFileService, quotaService, config.Upload, baseLogger).WithQuotaGuard(quotaGuard),
		ListFiles:              handler.NewListFilesHandler(listFilesService, baseLogger),
		DownloadFile:           handler.NewDownloadFileHandler(downloadFileService, baseLogger),
		UpdateFileContent:      handler.NewUpdateFileContentHandler(updateFileContentService, baseLogger),
		FileVersions:           handler.NewFileVersionHandler(fileVersionService, baseLogger),
		DeleteFile:             handler.NewDeleteFileHandler(deleteFileService, baseLogger),
		RenameFile:             handler.NewRenameFileHandler(renameFileService, baseLogger),
		MoveFile:               handler.NewMoveFileHandler(moveFileService, baseLogger),
		Search:                 handler.NewSearchHandler(searchService, baseLogger),
		Trash:                  handler.NewTrashHandler(trashService, baseLogger),
		InstantUpload:          handler.NewInstantUploadHandler(instantUploadService, baseLogger),
		UploadConcurrencyGuard: uploadConcurrencyGuard,
		MetricsEnabled:         config.Observability.MetricsEnabled,
		RedisClient:            redisClient,
	}
	httpRouter, err := router.NewRouter(baseLogger, jwtService, handlers, config.Abuse, config.Upload, config.Security)
	if err != nil {
		return nil, fmt.Errorf("create router: %w", err)
	}
	httpRouter.GET("/livez", func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		c.JSON(http.StatusOK, gin.H{"status": "alive"})
	})
	httpRouter.GET("/readyz", func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		checkCtx, cancel := context.WithTimeout(c.Request.Context(), 3*time.Second)
		defer cancel()
		if err := sqlDB.PingContext(checkCtx); err != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"status": "unavailable", "component": "database"})
			return
		}
		if checker, ok := objectStorage.(interface{ Check(context.Context) error }); ok {
			if err := checker.Check(checkCtx); err != nil {
				if !storageUnavailable.Swap(true) {
					baseLogger.Errorf("storage backend %q became unavailable: %v", config.Storage.Backend, err)
				}
				c.JSON(http.StatusServiceUnavailable, gin.H{"status": "unavailable", "component": "storage"})
				return
			}
			if storageUnavailable.Swap(false) {
				baseLogger.Infof("storage backend %q is available again", config.Storage.Backend)
			}
		}
		c.JSON(http.StatusOK, gin.H{"status": "ready", "storage_backend": config.Storage.Backend})
	})

	cleanupCtx, cleanupCancel := context.WithCancel(context.Background())
	cleanupDone := make(chan struct{})
	var cleanupPublisher outbox.CleanupPublisher
	if rabbitClient != nil {
		cleanupPublisher = rabbitClient
		go func() {
			if err := rabbitClient.RunConsumer(cleanupCtx, objectStorage.Delete); err != nil && cleanupCtx.Err() == nil {
				baseLogger.Errorf("rabbitmq cleanup consumer exited: %v", err)
			}
		}()
		go func() {
			ticker := time.NewTicker(config.RabbitMQ.DLQReplayInterval)
			defer ticker.Stop()
			for {
				select {
				case <-cleanupCtx.Done():
					return
				case <-ticker.C:
					if replayed, err := rabbitClient.ReplayDLQ(cleanupCtx, 50); err != nil && cleanupCtx.Err() == nil {
						baseLogger.Errorf("dlq replay failed: %v", err)
					} else if replayed > 0 {
						baseLogger.Infof("dlq replayed %d storage cleanup messages", replayed)
					}
				}
			}
		}()
	}
	outboxRelay := outbox.NewRelay(outboxRepository, cleanupPublisher, objectStorage, 100)
	go func() {
		ticker := time.NewTicker(config.RabbitMQ.OutboxRelayInterval)
		defer ticker.Stop()
		for {
			select {
			case <-cleanupCtx.Done():
				return
			case <-ticker.C:
				if sent, failed, err := outboxRelay.RelayOnce(cleanupCtx); err != nil && cleanupCtx.Err() == nil {
					baseLogger.Errorf("outbox relay failed: %v", err)
				} else if sent > 0 || failed > 0 {
					baseLogger.WithFields(logger.Fields{"sent": sent, "failed": failed}).Info("outbox relay cycle completed")
				}
			}
		}
	}()
	go runOrphanCleanupWorker(
		cleanupCtx,
		orphanCleanupService,
		trashService,
		config.Storage.CleanupInterval,
		config.Storage.CleanupBatch,
		baseLogger.WithFields(logger.Fields{"module": "orphan_cleanup"}),
		cleanupDone,
	)

	cleanup = false
	return &App{
		config:        config,
		router:        httpRouter,
		sqlDB:         sqlDB,
		cleanupCancel: cleanupCancel,
		cleanupDone:   cleanupDone,
		storageCloser: storageCloser,
		redisCloser:   redisCloser,
		rabbitCloser:  rabbitCloser,
		logger:        baseLogger,
	}, nil
}

func newObjectStorage(config setting.StorageConfig) (storage.Storage, io.Closer, error) {
	switch config.Backend {
	case "local":
		objects, err := storage.NewStorage(config.Root)
		return objects, nil, err
	case "grpc":
		objects, err := grpcstore.NewWithTLS(config.GRPCAddress, config.GRPCTimeout, grpcstore.TLSOptions{
			CAFile: config.TLSCAFile, ServerName: config.TLSServerName,
			ClientCertFile: config.TLSClientCertFile, ClientKeyFile: config.TLSClientKeyFile,
		})
		if err != nil {
			return nil, nil, err
		}
		return objects, objects, nil
	default:
		return nil, nil, fmt.Errorf("unsupported storage backend %q", config.Backend)
	}
}

func requireStorageReady(objects storage.Storage, backend, address string) error {
	checker, ok := objects.(interface{ Check(context.Context) error })
	if !ok {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := checker.Check(ctx); err != nil {
		return fmt.Errorf("storage backend %q at %q unavailable at startup: %w", backend, address, err)
	}
	return nil
}

// Run 启动 HTTP 服务，并在收到进程终止信号后优雅停止。
func (a *App) Run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	addr := net.JoinHostPort(a.config.Server.Listen, a.config.Server.Port)
	server := a.newHTTPServer(addr)
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen for HTTP requests: %w", err)
	}
	return a.serveHTTP(ctx, server, listener)
}

func (a *App) newHTTPServer(addr string) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           a.router,
		ReadHeaderTimeout: a.config.Server.ReadHeaderTimeout,
		ReadTimeout:       a.config.Server.ReadTimeout,
		WriteTimeout:      a.config.Server.WriteTimeout,
		IdleTimeout:       a.config.Server.IdleTimeout,
		MaxHeaderBytes:    a.config.Server.MaxHeaderBytes,
	}
}

func (a *App) serveHTTP(ctx context.Context, server *http.Server, listener net.Listener) error {
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- server.Serve(listener)
	}()

	select {
	case err := <-serveErr:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return fmt.Errorf("serve HTTP requests: %w", err)
	case <-ctx.Done():
	}

	cleanupErr := make(chan error, 1)
	go func() { cleanupErr <- a.stopCleanup() }()
	if a.logger != nil {
		a.logger.Info("shutdown requested; draining HTTP requests")
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), a.config.Server.ShutdownTimeout)
	defer cancel()
	var httpErr error
	if err := server.Shutdown(shutdownCtx); err != nil {
		closeErr := server.Close()
		httpErr = errors.Join(fmt.Errorf("shutdown HTTP server: %w", err), closeErr)
	} else {
		err := <-serveErr
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			httpErr = fmt.Errorf("serve HTTP requests: %w", err)
		}
	}
	return errors.Join(httpErr, <-cleanupErr)
}

// Close 释放应用持有的资源。
func (a *App) Close() error {
	cleanupErr := a.stopCleanup()
	if cleanupErr != nil {
		// 清理仍在使用共享资源时不要再等待或并发关闭它们；进程会带错退出。
		return cleanupErr
	}
	var rabbitErr error
	if a.rabbitCloser != nil {
		rabbitErr = a.rabbitCloser.Close()
	}
	var redisErr error
	if a.redisCloser != nil {
		redisErr = a.redisCloser.Close()
	}
	var storageErr error
	if a.storageCloser != nil {
		storageErr = a.storageCloser.Close()
	}
	var databaseErr error
	if a.sqlDB != nil {
		databaseErr = a.sqlDB.Close()
	}
	return errors.Join(cleanupErr, rabbitErr, redisErr, storageErr, databaseErr)
}

func (a *App) stopCleanup() error {
	a.cleanupStop.Do(func() {
		if a.cleanupCancel != nil {
			a.cleanupCancel()
		}
		if a.cleanupDone == nil {
			return
		}
		timer := time.NewTimer(a.config.Server.CleanupShutdownTimeout)
		defer timer.Stop()
		select {
		case <-a.cleanupDone:
		case <-timer.C:
			a.cleanupErr = fmt.Errorf("cleanup worker did not stop within %s", a.config.Server.CleanupShutdownTimeout)
		}
	})
	return a.cleanupErr
}

func runOrphanCleanupWorker(
	ctx context.Context,
	cleanup *service.OrphanCleanupService,
	trash *service.TrashService,
	interval time.Duration,
	batch int,
	workerLogger *logger.Logger,
	done chan<- struct{},
) {
	defer close(done)
	run := func() {
		result, err := cleanup.Run(ctx)
		if err != nil {
			if ctx.Err() == nil {
				workerLogger.Errorf("orphan cleanup failed: %v", err)
			}
		} else {
			workerLogger.WithFields(logger.Fields{
				"database_candidates": result.DatabaseCandidates,
				"database_deleted":    result.DatabaseDeleted,
				"storage_scanned":     result.StorageScanned,
				"storage_deleted":     result.StorageDeleted,
				"failures":            result.Failures,
			}).Info("orphan cleanup completed")
		}
		if ctx.Err() != nil {
			return
		}

		trashResult, err := trash.PurgeExpiredTrash(ctx, time.Now(), batch)
		if err != nil {
			if ctx.Err() == nil {
				workerLogger.Errorf("expired trash cleanup failed: %v", err)
			}
			return
		}
		workerLogger.WithFields(logger.Fields{
			"trash_candidates":       trashResult.Candidates,
			"trash_deleted":          trashResult.Deleted,
			"trash_cleanup_failures": trashResult.CleanupFailures,
			"trash_failures":         trashResult.Failures,
		}).Info("expired trash cleanup completed")
	}

	run()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			run()
		}
	}
}
