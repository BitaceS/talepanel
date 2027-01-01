package router

import (
	"context"
	"time"

	"github.com/BitaceS/talepanel/api/internal/alerting"
	"github.com/BitaceS/talepanel/api/internal/config"
	"github.com/BitaceS/talepanel/api/internal/daemon"
	"github.com/BitaceS/talepanel/api/internal/handlers"
	"github.com/BitaceS/talepanel/api/internal/middleware"
	"github.com/BitaceS/talepanel/api/internal/models"
	"github.com/BitaceS/talepanel/api/internal/services"
	"github.com/gin-contrib/cors"
	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
)

// SetupRouter wires the full middleware stack and all route groups onto a new
// Gin engine and returns it. ctx is used for background workers (alert evaluator)
// and should be cancelled on process shutdown.
func SetupRouter(
	ctx context.Context,
	cfg *config.Config,
	db *pgxpool.Pool,
	rdb *redis.Client,
	log *zap.Logger,
) *gin.Engine {
	if cfg.IsDevelopment() {
		gin.SetMode(gin.DebugMode)
	} else {
		gin.SetMode(gin.ReleaseMode)
	}

	r := gin.New()

	// Trust only explicitly configured proxies for X-Forwarded-For / X-Real-IP.
	// With none configured this trusts no proxy, so ClientIP() returns the real
	// peer address — a client cannot spoof its IP to bypass the per-IP rate
	// limiter or poison audit logs. SetTrustedProxies only errors on malformed
	// CIDRs; log and continue with Gin's safe internal default in that case.
	if err := r.SetTrustedProxies(cfg.TrustedProxies); err != nil {
		log.Warn("invalid TRUSTED_PROXIES, falling back to default", zap.Error(err))
	}

	// ── Global middleware ──────────────────────────────────────────────────────
	r.Use(gin.Recovery())
	r.Use(middleware.RequestID())
	r.Use(middleware.GinLogger(log))
	r.Use(middleware.SecurityHeaders(!cfg.IsDevelopment()))
	r.Use(corsMiddleware(cfg))
	// Cap request bodies (1 MiB default, per-route exceptions for uploads and
	// daemon callbacks) so no handler can be made to buffer unbounded input.
	r.Use(middleware.BodyLimit())

	// ── Daemon client pool ─────────────────────────────────────────────────────
	// Starts empty; nodes populate it via POST /nodes/:id/heartbeat.
	daemonPool := daemon.NewClientPool(log)

	// ── Services ──────────────────────────────────────────────────────────────
	authSvc := services.NewAuthService(db, rdb, cfg)
	serverSvc := services.NewServerService(db)
	nodeSvc := services.NewNodeService(db)
	modSvc := services.NewModService(db)
	modtaleSvc := services.NewModtaleService(cfg.ModtaleAPIKey)
	modSvc.SetModtale(modtaleSvc)
	cfSvc := services.NewCurseForgeService(cfg.CurseForgeAPIKey, cfg.CurseForgeGameID)
	appSettingsSvc := services.NewAppSettingsService(db, cfg.TOTPEncKey)
	// Override env-baked CurseForge key with the DB-stored one if present.
	// Errors are logged but non-fatal: the env value remains active.
	if dbKey, err := appSettingsSvc.Get(ctx, "curseforge_api_key"); err != nil {
		log.Warn("could not load curseforge_api_key from app_settings", zap.Error(err))
	} else if dbKey != "" {
		cfSvc.SetAPIKey(dbKey)
	}
	// Give the daemon pool the panel's mTLS material so mTLS-ready nodes are
	// reached over https. Without it the panel still starts and talks legacy
	// http+bearer to every node. The manager keeps it current afterwards
	// (CA rotation, panel client certificate renewal while running).
	mtlsMgr := services.NewMTLSManager(db, appSettingsSvc, daemonPool, log)
	if err := mtlsMgr.Refresh(ctx); err != nil {
		log.Warn("could not load panel mTLS material; daemon calls stay on legacy http", zap.Error(err))
	} else if err := mtlsMgr.BackfillFingerprints(ctx); err != nil {
		log.Warn("recording issuing CA of existing node certificates failed", zap.Error(err))
	}
	go mtlsMgr.Run(ctx)

	worldSvc := services.NewWorldService(db)
	playerSvc := services.NewPlayerService(db)
	networkRoutingSvc := services.NewNetworkRoutingServiceWithLogger(db, log)
	// Re-write every networked server's mod config once per start, so configs
	// follow format changes (e.g. per-server ticket keys) without a manual sync.
	go func() {
		ctx, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		if err := networkRoutingSvc.DistributeAll(ctx); err != nil {
			log.Warn("redistributing network mod configs on startup failed", zap.Error(err))
		}
	}()
	backupDestSvc := services.NewBackupDestinationService(db, cfg.TOTPEncKey, daemonPool, log)
	backupSvc := services.NewBackupService(db, daemonPool, backupDestSvc, appSettingsSvc, log)
	smtpEnv := envSMTPConfig(cfg)
	smtpNotifier := alerting.NewSMTPNotifier(smtpEnv, log)
	// Email settings saved in the panel win over the SMTP_* env vars.
	if dbSMTP, err := appSettingsSvc.GetSMTP(ctx); err != nil {
		log.Warn("could not load smtp settings from app_settings", zap.Error(err))
	} else if dbSMTP != nil {
		smtpNotifier.SetConfig(*dbSMTP)
	}
	webhookNotifier := alerting.NewWebhookNotifier(log)
	discordNotifier := alerting.NewDiscordNotifier(log)
	notifier := alerting.NewMultiNotifier(smtpNotifier, webhookNotifier, discordNotifier, log)
	// "New sign-in" emails (opt-out per user; only with SMTP configured).
	authSvc.SetLoginAlerts(services.NewLoginAlertService(db, smtpNotifier, log))
	alertSvc := services.NewAlertService(db, notifier, log)
	evaluator := alerting.NewAlertEvaluator(alertSvc, log)
	go evaluator.Start(ctx)
	go backupSvc.StartScheduler(ctx)

	// New services
	permSvc := services.NewPermissionService(db)
	hytaleVersionSvc := services.NewHytaleVersionService(rdb, services.HytaleMavenBaseURL, log)
	serverUpdateSvc := services.NewServerUpdateService(serverSvc, hytaleVersionSvc, backupSvc, daemonPool, log)
	go serverUpdateSvc.RunStaleInstallSweeper(ctx)
	serverTaskSvc := services.NewServerTaskService(db, permSvc,
		services.NewDaemonTaskExecutor(serverSvc, daemonPool, serverUpdateSvc), log)
	go serverTaskSvc.StartScheduler(ctx)
	profileSvc := services.NewProfileService(db)
	invSvc := services.NewInvitationService(db)
	dbSvc := services.NewDatabaseService(db, cfg.MariaDBDSN, cfg.MariaDBHost, cfg.MariaDBPort)
	updateSvc := services.NewUpdateService(rdb, cfg.AppVersion, log)

	// ── Handlers ──────────────────────────────────────────────────────────────
	secureCookie := !cfg.IsDevelopment()
	authH := handlers.NewAuthHandler(authSvc, cfg.JWTSecret, secureCookie)
	serverH := handlers.NewServerHandler(serverSvc, nodeSvc, daemonPool, cfg.DaemonServersDir, log, alertSvc)
	serverH.SetUpdates(serverUpdateSvc)
	serverMetricsSvc := services.NewServerMetricsService(db)
	serverH.SetServerMetrics(serverMetricsSvc)
	serverH.SetDatabaseService(dbSvc)
	serverH.SetNetworkRouting(networkRoutingSvc)
	// Live event stream: log ingest and status updates wake open streams via
	// Redis pub/sub (see handlers/server_stream.go).
	streamTickets := services.NewStreamTicketService(rdb)
	serverEvents := services.NewServerEvents(rdb, log)
	go serverEvents.Run(ctx)
	serverSvc.SetEvents(serverEvents)
	serverH.SetStreaming(ctx, streamTickets, serverEvents)
	templateH := handlers.NewServerTemplateHandler(services.NewServerTemplateService(db), log)
	nodeH := handlers.NewNodeHandler(nodeSvc, daemonPool, log, cfg.IsDevelopment(), alertSvc)
	nodeH.SetServerMetrics(serverMetricsSvc)
	nodeH.SetMTLS(mtlsMgr)
	enrollmentSvc := services.NewEnrollmentService(db)
	enrollmentH := handlers.NewEnrollmentHandler(enrollmentSvc, log)
	healthH := handlers.NewHealthHandler(db, rdb, cfg.DeploymentProfile, updateSvc, cfg.AppVersion, cfg.SetupCodeHash != "")
	modH := handlers.NewModHandler(modSvc, cfSvc, daemonPool, log)
	modH.SetModtale(modtaleSvc)
	gameCmdSvc := services.NewGameCommandService(db)
	gameCmdH := handlers.NewGameCommandHandler(gameCmdSvc, serverSvc, log)
	worldH := handlers.NewWorldHandler(worldSvc, serverSvc, log)
	playerH := handlers.NewPlayerHandler(playerSvc, serverSvc, log)
	networkRoutingH := handlers.NewNetworkRoutingHandler(networkRoutingSvc, log)
	backupH := handlers.NewBackupHandler(backupSvc, permSvc, log)
	serverTaskH := handlers.NewServerTaskHandler(serverTaskSvc, log)
	backupDestH := handlers.NewBackupDestinationHandler(backupDestSvc, log)
	alertH := handlers.NewAlertHandler(alertSvc, log)

	// New handlers
	profileH := handlers.NewProfileHandler(profileSvc, log)
	invH := handlers.NewInvitationHandler(invSvc, log)
	dbH := handlers.NewDatabaseHandler(dbSvc, log)
	pluginH := handlers.NewPluginHandler(modSvc, serverSvc, log)

	// ── Rate limiters ─────────────────────────────────────────────────────────
	devMode := cfg.IsDevelopment()
	// Each limiter counts in its own bucket. The strict one guards only the
	// routes that take credentials; signed-in /auth routes use the general one.
	generalLimiter := middleware.RateLimit(rdb, "general", cfg.RateLimitPerMin, devMode)
	authLimiter := middleware.RateLimit(rdb, "auth", 30, devMode)

	// ── Auth middleware ────────────────────────────────────────────────────────
	// Admins and owners without 2FA are limited to their own account while
	// the owner requires 2FA for staff (Admin → Integrations).
	securityPolicySvc := services.NewSecurityPolicyService(appSettingsSvc, log)
	authH.SetSecurityPolicy(securityPolicySvc)
	authRequired := middleware.AuthRequired(db, rdb, cfg.JWTSecret,
		middleware.WithStaff2FA(securityPolicySvc.RequireStaff2FA))

	oidcSvc := services.NewOIDCService(db, rdb, appSettingsSvc, authSvc, log, cfg.IsDevelopment())
	oidcH := handlers.NewOIDCHandler(oidcSvc, authH, log)

	// Discord bot: slash commands arrive at the interactions endpoint; the
	// status message is refreshed in the background.
	discordSvc := services.NewDiscordService(db, rdb, appSettingsSvc, serverSvc, permSvc, securityPolicySvc, log)
	discordSvc.SetPower(serverH)
	go discordSvc.Run(ctx)
	discordH := handlers.NewDiscordHandler(discordSvc, log)

	// SFTP: credentials per user, login checks for the nodes.
	sftpSvc := services.NewSFTPService(db, rdb, permSvc, securityPolicySvc, log)
	sftpH := handlers.NewSFTPHandler(sftpSvc, log)
	// Outside the v1 group on purpose: Discord authenticates every request
	// with its signature, the body carries the interaction's reply token (so
	// it must not go into the request audit log; the service writes its own
	// entries), and a per-IP limit would throttle Discord's own addresses.
	r.POST("/api/v1/discord/interactions", discordH.Interactions)

	// ── API v1 base group with audit logging ───────────────────────────────────
	v1 := r.Group("/api/v1")
	v1.Use(middleware.AuditLog(db, log))

	// Health — unauthenticated, no rate limit
	healthGroup := v1.Group("/health")
	{
		healthGroup.GET("", healthH.Liveness)
		healthGroup.GET("/ready", healthH.Readiness)
		healthGroup.GET("/setup", healthH.SetupStatus)
		healthGroup.GET("/config", healthH.PublicConfig)
	}

	// First-owner setup with the installer's one-time code. Shares the auth
	// rate limiter; answers 404 unless SETUP_CODE_HASH is configured.
	setupGroup := v1.Group("/setup")
	setupGroup.Use(authLimiter)
	{
		setupGroup.POST("/complete", authH.CompleteSetup)
	}

	// Auth — strict rate limit on the routes that take a password, a code or
	// start SSO; the general one for the rest. Refresh needs a valid 256-bit
	// refresh token (nothing to guess) and runs on every panel load, so a
	// strict per-IP limit there only signs out people behind a shared IP.
	authGroup := v1.Group("/auth")
	{
		authGroup.POST("/refresh", generalLimiter, authH.Refresh)

		authPublic := authGroup.Group("")
		authPublic.Use(authLimiter)
		authPublic.POST("/register", authH.Register)
		authPublic.POST("/login", authH.Login)
		authPublic.POST("/totp/verify", authH.VerifyTOTP)

		// Sign-in with the owner-configured OpenID Connect provider.
		authPublic.GET("/oidc", oidcH.Public)
		authPublic.GET("/oidc/start", oidcH.Start)
		authPublic.GET("/oidc/callback", oidcH.Callback)

		// These require a valid access token.
		authProtected := authGroup.Group("")
		authProtected.Use(generalLimiter, authRequired)
		{
			// Connect the signed-in account to the SSO provider.
			authProtected.GET("/oidc/link", oidcH.LinkStatus)
			authProtected.POST("/oidc/link", oidcH.Link)

			// Link a Discord account for the bot's /server commands.
			authProtected.GET("/discord", discordH.LinkStatus)
			authProtected.POST("/discord/code", discordH.CreateLinkCode)
			authProtected.DELETE("/discord", discordH.Unlink)

			// SFTP credentials: SSH public keys and a generated SFTP password.
			authProtected.GET("/ssh-keys", sftpH.ListKeys)
			authProtected.POST("/ssh-keys", sftpH.AddKey)
			authProtected.DELETE("/ssh-keys/:key_id", sftpH.DeleteKey)
			authProtected.POST("/sftp-password", sftpH.NewPassword)
			authProtected.DELETE("/sftp-password", sftpH.ClearPassword)

			authProtected.POST("/logout", authH.Logout)
			authProtected.GET("/me", authH.Me)
			authProtected.PATCH("/password", authH.ChangePassword)

			// 2FA (TOTP) self-service
			authProtected.POST("/totp/setup", authH.SetupTOTP)
			authProtected.POST("/totp/confirm", authH.ConfirmTOTP)
			authProtected.POST("/totp/disable", authH.DisableTOTP)
			authProtected.POST("/2fa/recovery-codes", authH.RegenerateRecoveryCodes)
			authProtected.GET("/2fa/recovery-codes/status", authH.RecoveryCodeStatus)

			// Profile
			authProtected.GET("/profile", profileH.GetProfile)
			authProtected.PATCH("/profile", profileH.UpdateProfile)
			authProtected.GET("/profile/notifications", profileH.GetNotificationPrefs)
			authProtected.PUT("/profile/notifications", profileH.SetNotificationPrefs)

			// Activity & Sessions (Phase 4)
			authProtected.GET("/activity", authH.GetActivity)
			authProtected.GET("/sessions", authH.GetSessions)
			authProtected.DELETE("/sessions/:id", authH.RevokeSession)
		}
	}

	// Servers — requires user authentication, general rate limit.
	//
	// Every /servers/:id/* route is additionally guarded by
	// RequireServerPermission, which enforces tenant isolation: the caller must
	// be the server's owner, an explicit member with the mapped permission, or
	// cluster staff (admin/owner). Without this, any authenticated user could
	// act on any server by ID (IDOR). The permission passed to rsp() selects
	// which action a non-owner member is allowed to perform.
	rsp := func(perm string) gin.HandlerFunc {
		return middleware.RequireServerPermission(permSvc, perm)
	}
	hytaleAuthSvc := services.NewHytaleAuthService(appSettingsSvc, services.DefaultHytaleAuthEndpoints, log)
	serverH.SetHytaleAuth(hytaleAuthSvc)
	hytaleH := handlers.NewHytaleHandler(hytaleVersionSvc, hytaleAuthSvc, log)
	hytaleGroup := v1.Group("/hytale")
	hytaleGroup.Use(authRequired, generalLimiter)
	hytaleGroup.GET("/versions", hytaleH.Versions)

	// Live event stream (SSE). EventSource cannot send an Authorization
	// header, so this route authenticates with a single-use ticket from
	// POST /servers/:id/stream-ticket instead of AuthRequired; the
	// per-server permission check is the same as GET /servers/:id/logs.
	streamGroup := v1.Group("/servers")
	streamGroup.Use(generalLimiter)
	streamGroup.GET("/:id/stream", middleware.StreamTicketAuth(db, streamTickets), rsp("server.view"), serverH.StreamEvents)

	serverGroup := v1.Group("/servers")
	serverGroup.Use(authRequired, generalLimiter)
	{
		// Collection routes have no :id and cannot be per-server scoped.
		serverGroup.GET("", serverH.ListServers)
		serverGroup.GET("/activity", playerH.DashboardActivity)
		serverGroup.POST("", middleware.RequirePermission(permSvc, "server.create"), serverH.CreateServer)

		serverGroup.GET("/:id", rsp("server.view"), serverH.GetServer)
		serverGroup.PATCH("/:id", rsp("server.manage"), serverH.UpdateServer)
		serverGroup.DELETE("/:id", rsp("server.delete"), serverH.DeleteServer)
		serverGroup.POST("/:id/start", rsp("server.start"), serverH.StartServer)
		serverGroup.POST("/:id/stop", rsp("server.stop"), serverH.StopServer)
		serverGroup.POST("/:id/restart", rsp("server.start"), serverH.RestartServer)
		serverGroup.POST("/:id/kill", rsp("server.stop"), serverH.KillServer)
		// Re-fetch the Hytale server files (exit codes 8/11). Replaces the
		// binaries, so it is a manage-level action, not a power action.
		serverGroup.POST("/:id/reinstall", rsp("server.manage"), serverH.ReinstallServer)
		// Hytale updates: installed vs. newest build; "Update now" backs up,
		// stops, reinstalls and starts, so it needs manage like reinstall.
		serverGroup.GET("/:id/update", rsp("server.view"), serverH.GetUpdate)
		serverGroup.POST("/:id/update", rsp("server.manage"), serverH.StartUpdate)
		serverGroup.GET("/:id/metrics", rsp("server.view"), serverH.GetMetrics)
		serverGroup.GET("/:id/metrics/history", rsp("server.view"), serverH.GetMetricsHistory)
		serverGroup.GET("/:id/logs", rsp("server.view"), serverH.GetLogs)
		serverGroup.POST("/:id/stream-ticket", rsp("server.view"), serverH.IssueStreamTicket)
		serverGroup.POST("/:id/console", rsp("server.console"), serverH.SendConsoleCommand)
		// Migration places a server on another node, spending that node's
		// capacity — an operator action, not something a server owner decides.
		serverGroup.POST("/:id/migrate", middleware.RequireRole(models.RoleAdmin), rsp("server.manage"), serverH.MigrateServer)

		// File browser
		serverGroup.GET("/:id/files", rsp("server.files"), serverH.ListFiles)
		serverGroup.GET("/:id/files/content", rsp("server.files"), serverH.GetFileContent)
		serverGroup.PUT("/:id/files/content", rsp("server.files"), serverH.WriteFileContent)
		serverGroup.DELETE("/:id/files", rsp("server.files"), serverH.DeleteFile)
		serverGroup.POST("/:id/files/directory", rsp("server.files"), serverH.CreateDirectory)
		serverGroup.POST("/:id/files/rename", rsp("server.files"), serverH.RenameFile)
		serverGroup.POST("/:id/files/upload", rsp("server.files"), serverH.UploadFile)
		serverGroup.GET("/:id/files/download", rsp("server.files"), serverH.DownloadFile)
		serverGroup.POST("/:id/files/extract", rsp("server.files"), serverH.ExtractArchive)
		serverGroup.POST("/:id/files/archive", rsp("server.files"), serverH.CreateArchive)
		serverGroup.GET("/:id/sftp", rsp("server.files"), sftpH.ConnectionInfo)

		serverGroup.GET("/:id/mods", rsp("server.view"), modH.ListMods)
		serverGroup.POST("/:id/mods/upload", rsp("mod.install"), modH.UploadMod)
		serverGroup.POST("/:id/mods", rsp("mod.install"), modH.InstallMod)
		serverGroup.DELETE("/:id/mods/:filename", rsp("mod.remove"), modH.RemoveMod)
		serverGroup.PATCH("/:id/mods/:filename/toggle", rsp("mod.install"), modH.ToggleMod)
		serverGroup.PATCH("/:id/mods/:filename", rsp("mod.install"), modH.SwitchModVersion)

		// Plugins — the daemon scans mods/ AND plugins/ into the same table.
		// Toggling is the same rename-based mechanism as for mods; the row's
		// mod_dir decides which directory the daemon renames in.
		serverGroup.GET("/:id/plugins", rsp("server.view"), pluginH.ListPlugins)
		serverGroup.PATCH("/:id/plugins/:filename/toggle", rsp("mod.install"), pluginH.TogglePlugin)

		// Game Control — predefined command templates
		serverGroup.GET("/:id/game-commands", rsp("server.view"), gameCmdH.ListGameCommands)
		serverGroup.POST("/:id/game-commands", rsp("server.console"), gameCmdH.CreateGameCommand)
		serverGroup.POST("/:id/game-commands/execute", rsp("server.console"), gameCmdH.ExecuteGameCommand)
		serverGroup.DELETE("/:id/game-commands/:cmdId", rsp("server.console"), gameCmdH.DeleteGameCommand)

		// Worlds
		serverGroup.GET("/:id/worlds", rsp("server.view"), worldH.ListWorlds)
		serverGroup.POST("/:id/worlds", rsp("server.manage"), worldH.CreateWorld)
		serverGroup.POST("/:id/worlds/:worldId/activate", rsp("server.manage"), worldH.SetActiveWorld)
		serverGroup.DELETE("/:id/worlds/:worldId", rsp("server.manage"), worldH.DeleteWorld)

		// Players
		serverGroup.GET("/:id/players", rsp("server.view"), playerH.ListPlayers)
		serverGroup.GET("/:id/players/:playerId", rsp("server.view"), playerH.GetPlayer)
		serverGroup.GET("/:id/players/:playerId/sessions", rsp("server.view"), playerH.GetPlayerSessions)
		serverGroup.POST("/:id/players/:playerId/ban", rsp("player.ban"), playerH.BanPlayer)
		serverGroup.POST("/:id/players/:playerId/unban", rsp("player.ban"), playerH.UnbanPlayer)
		serverGroup.POST("/:id/players/:playerId/kick", rsp("player.ban"), playerH.KickPlayer)
		serverGroup.PATCH("/:id/players/:playerId/whitelist", rsp("player.whitelist"), playerH.SetWhitelist)
		serverGroup.PATCH("/:id/players/:playerId/op", rsp("player.ban"), playerH.SetOp)
		serverGroup.PATCH("/:id/players/:playerId/mute", rsp("player.ban"), playerH.SetMute)

		// Backup schedules (per-server)
		serverGroup.GET("/:id/backup-schedules", rsp("server.view"), backupH.ListSchedules)

		// Scheduled tasks (restart / console command / broadcast). The task
		// id is always looked up together with :id, so a task of another
		// server is a 404 even for someone who manages this one.
		serverGroup.GET("/:id/tasks", rsp("server.view"), serverTaskH.ListTasks)
		serverGroup.POST("/:id/tasks", rsp("server.manage"), serverTaskH.CreateTask)
		serverGroup.PATCH("/:id/tasks/:taskId", rsp("server.manage"), serverTaskH.UpdateTask)
		serverGroup.DELETE("/:id/tasks/:taskId", rsp("server.manage"), serverTaskH.DeleteTask)

		// Invitations (Phase 3) — managing members is a manage-level action.
		serverGroup.POST("/:id/invitations", rsp("server.manage"), invH.CreateInvitation)
		serverGroup.GET("/:id/invitations", rsp("server.manage"), invH.ListInvitations)
		serverGroup.DELETE("/:id/invitations/:invId", rsp("server.manage"), invH.RevokeInvitation)

		// Database (Phase 7)
		serverGroup.GET("/:id/database", rsp("database.view"), dbH.GetDatabase)
		serverGroup.POST("/:id/database", rsp("database.reset"), dbH.CreateDatabase)
		serverGroup.DELETE("/:id/database", rsp("database.reset"), dbH.DeleteDatabase)
		serverGroup.POST("/:id/database/reset-password", rsp("database.reset"), dbH.ResetPassword)
	}

	// Invitations — accept/decline by token, list my invitations
	invGroup := v1.Group("/invitations")
	invGroup.Use(authRequired, generalLimiter)
	{
		invGroup.GET("/mine", invH.ListMyInvitations)
		invGroup.POST("/:token/accept", invH.AcceptInvitation)
		invGroup.POST("/:token/decline", invH.DeclineInvitation)
	}

	// CurseForge proxy — auth required, general rate limit
	cfGroup := v1.Group("/curseforge")
	cfGroup.Use(authRequired, generalLimiter)
	{
		cfGroup.GET("/search", modH.SearchMods)
		cfGroup.GET("/mods/:mod_id/files", modH.GetModFiles)
	}

	// Modtale proxy — auth required, general rate limit. No key needed
	// upstream; the service caches to stay under Modtale's per-IP limit.
	mtGroup := v1.Group("/modtale")
	mtGroup.Use(authRequired, generalLimiter)
	{
		mtGroup.GET("/search", modH.SearchModtale)
		mtGroup.GET("/projects/:project_id/versions", modH.GetModtaleVersions)
	}

	// API keys — a signed-in user's own keys. Keys cannot call these routes
	// (they are not in models.APIKeyRoutes), so a key cannot mint keys.
	apiKeyH := handlers.NewAPIKeyHandler(services.NewAPIKeyService(db, permSvc), log)
	apiKeyGroup := v1.Group("/api-keys")
	apiKeyGroup.Use(authRequired, generalLimiter)
	{
		apiKeyGroup.GET("", apiKeyH.List)
		apiKeyGroup.POST("", apiKeyH.Create)
		apiKeyGroup.DELETE("/:keyId", apiKeyH.Delete)
	}

	// Backups — requires user authentication, general rate limit
	backupGroup := v1.Group("/backups")
	backupGroup.Use(authRequired, generalLimiter)
	{
		backupGroup.GET("", backupH.ListBackups)
		backupGroup.POST("", backupH.CreateBackup)
		backupGroup.DELETE("/:backupId", backupH.DeleteBackup)
		backupGroup.POST("/:backupId/restore", backupH.RestoreBackup)
		backupGroup.GET("/:backupId/download", backupH.DownloadBackup)
		backupGroup.POST("/:backupId/upload", backupH.RetryUpload)
	}

	// Server templates for the create-server form (managed under /admin).
	v1.GET("/server-templates", authRequired, generalLimiter, templateH.List)

	// Off-site destinations picker (names only; managed under /admin).
	v1.GET("/backup-destinations", authRequired, generalLimiter, backupDestH.ListSummaries)

	// Backup schedules — requires user authentication, general rate limit
	scheduleGroup := v1.Group("/backup-schedules")
	scheduleGroup.Use(authRequired, generalLimiter)
	{
		scheduleGroup.POST("", backupH.CreateSchedule)
		scheduleGroup.PATCH("/:scheduleId", backupH.ToggleSchedule)
		scheduleGroup.DELETE("/:scheduleId", backupH.DeleteSchedule)
	}

	// Alerts — requires user authentication, general rate limit
	alertGroup := v1.Group("/alerts")
	alertGroup.Use(authRequired, generalLimiter)
	{
		alertGroup.GET("/rules", alertH.ListRules)
		alertGroup.POST("/rules", alertH.CreateRule)
		alertGroup.PATCH("/rules/:ruleId", alertH.ToggleRule)
		alertGroup.DELETE("/rules/:ruleId", alertH.DeleteRule)
		alertGroup.GET("/events", alertH.ListEvents)
		alertGroup.POST("/events/:eventId/resolve", alertH.ResolveEvent)
	}

	// Admin — requires admin role, general rate limit
	adminH := handlers.NewAdminHandler(authSvc, nodeSvc, permSvc, updateSvc, log)
	adminGroup := v1.Group("/admin")
	adminGroup.Use(middleware.RequireIPAllowlist(cfg.AdminIPAllowlist), authRequired, middleware.RequireRole(models.RoleAdmin), generalLimiter)
	{
		adminGroup.POST("/users", adminH.CreateUser)
		adminGroup.GET("/users", adminH.ListUsers)
		adminGroup.PATCH("/users/:id/role", adminH.UpdateUserRole)
		adminGroup.PATCH("/users/:id/active", adminH.ToggleUserActive)
		adminGroup.DELETE("/users/:id", adminH.DeleteUser)
		adminGroup.PATCH("/nodes/:id/status", adminH.UpdateNodeStatus)
		adminGroup.GET("/activity-logs", adminH.GetActivityLogs)

		// Admin permission management
		adminGroup.GET("/users/:id/permissions", adminH.GetUserPermissions)
		adminGroup.PUT("/users/:id/permissions", adminH.SetUserPermissions)

		// Enrollment: admin creates a short-lived one-shot token that the
		// daemon redeems via POST /nodes/enroll.
		adminGroup.POST("/nodes/enroll", enrollmentH.CreateEnrollment)

		// Update check
		adminGroup.GET("/update/check", adminH.CheckUpdate)

		// Integration settings (CurseForge etc.)
		integrationsH := handlers.NewIntegrationsHandler(appSettingsSvc, cfSvc)
		adminGroup.GET("/integrations/curseforge", integrationsH.GetCurseForge)
		adminGroup.PUT("/integrations/curseforge", integrationsH.UpdateCurseForge)

		// Email (SMTP) for alert notifications.
		smtpH := handlers.NewSMTPSettingsHandler(appSettingsSvc, smtpNotifier, smtpEnv)
		adminGroup.GET("/integrations/smtp", smtpH.GetSMTP)
		adminGroup.PUT("/integrations/smtp", smtpH.UpdateSMTP)
		adminGroup.POST("/integrations/smtp/test", smtpH.TestSMTP)

		// Backup encryption key (panel-managed). Status is admin-visible;
		// export and rotate are owner-only. All are audited by the v1 audit log.
		// Panel-wide security policy (staff 2FA). Owners change it.
		securityPolicyH := handlers.NewSecurityPolicyHandler(securityPolicySvc)
		adminGroup.GET("/security-policy", securityPolicyH.Get)
		adminGroup.PUT("/security-policy", middleware.RequireRole(models.RoleOwner), securityPolicyH.Update)

		// OpenID Connect provider for "Sign in with ...". Owners change it.
		adminGroup.GET("/sso", oidcH.GetSettings)
		adminGroup.PUT("/sso", middleware.RequireRole(models.RoleOwner), oidcH.UpdateSettings)

		// Discord bot (application, guild, status message). Owners change it.
		adminGroup.GET("/discord", discordH.GetSettings)
		adminGroup.PUT("/discord", middleware.RequireRole(models.RoleOwner), discordH.UpdateSettings)

		backupKeyH := handlers.NewBackupKeyHandler(appSettingsSvc)
		adminGroup.GET("/backup-key", backupKeyH.Status)
		adminGroup.GET("/backup-key/export", middleware.RequireRole(models.RoleOwner), backupKeyH.Export)
		adminGroup.POST("/backup-key/rotate", middleware.RequireRole(models.RoleOwner), backupKeyH.Rotate)

		// Node certificates and panel CA rotation. Owners rotate.
		mtlsH := handlers.NewMTLSAdminHandler(mtlsMgr, log)
		adminGroup.GET("/mtls", mtlsH.Status)
		adminGroup.POST("/mtls/rotation", middleware.RequireRole(models.RoleOwner), mtlsH.StartRotation)
		adminGroup.POST("/mtls/rotation/finish", middleware.RequireRole(models.RoleOwner), mtlsH.FinishRotation)
		adminGroup.POST("/mtls/rotation/cancel", middleware.RequireRole(models.RoleOwner), mtlsH.CancelRotation)

		// Off-site backup destinations (rclone remotes on the nodes).
		adminGroup.GET("/backup-destinations/providers", backupDestH.Providers)
		adminGroup.GET("/backup-destinations", backupDestH.List)
		adminGroup.POST("/backup-destinations", backupDestH.Create)
		adminGroup.PUT("/backup-destinations/:id", backupDestH.Update)
		adminGroup.DELETE("/backup-destinations/:id", backupDestH.Delete)
		adminGroup.POST("/backup-destinations/:id/test", backupDestH.Test)

		// Hytale account link: servers start authenticated with a minted game session.
		adminGroup.GET("/hytale-auth", hytaleH.AuthStatus)
		adminGroup.POST("/hytale-auth/device", hytaleH.StartDeviceLogin)
		adminGroup.POST("/hytale-auth/device/poll", hytaleH.PollDeviceLogin)
		adminGroup.PUT("/hytale-auth/profile", hytaleH.SelectProfile)
		adminGroup.DELETE("/hytale-auth", hytaleH.Unlink)

		// Server templates. Built-ins are read-only; custom ones can be saved
		// from an existing server's settings.
		adminGroup.POST("/server-templates", templateH.Create)
		adminGroup.PATCH("/server-templates/:id", templateH.Update)
		adminGroup.DELETE("/server-templates/:id", templateH.Delete)
		adminGroup.POST("/server-templates/from-server/:id", templateH.CreateFromServer)
	}

	// Public enrollment redemption — the token itself is the authentication.
	// Kept under a named subgroup with its own rate limiter so it cannot
	// be targeted independently of the rest of /nodes.
	enrollGroup := v1.Group("/nodes")
	enrollGroup.Use(authLimiter)
	{
		enrollGroup.POST("/enroll", enrollmentH.Redeem)
	}

	// Daemon callbacks — authenticated by node bearer token, NOT user JWT.
	// These routes are called by TaleDaemon nodes to report status and push logs.
	daemonGroup := v1.Group("/servers")
	daemonGroup.Use(middleware.DaemonNodeAuth(db))
	{
		daemonGroup.POST("/:id/daemon/status", serverH.DaemonStatusUpdate)
		daemonGroup.POST("/:id/daemon/logs", serverH.DaemonLogsIngest)
		daemonGroup.POST("/:id/daemon/plugins", pluginH.DaemonPluginReport)
		daemonGroup.POST("/:id/daemon/players", playerH.DaemonPlayerReport)
		daemonGroup.POST("/:id/daemon/worlds", worldH.DaemonWorldReport)
		daemonGroup.POST("/:id/daemon/game-session", serverH.DaemonGameSession)
	}

	// Network — the installation seen as one network rather than a list of
	// servers.  Not under /servers/:id because these routes are deliberately not
	// scoped to a single server: one player, one identity, one ban.
	networkGroup := v1.Group("/network")
	networkGroup.Use(authRequired, generalLimiter)
	{
		networkGroup.GET("/players", playerH.ListNetworkPlayers)
		networkGroup.POST("/players/:hytaleUuid/ban",
			middleware.RequirePermission(permSvc, "player.network_ban"), playerH.BanNetworkPlayer)
		networkGroup.POST("/players/:hytaleUuid/unban",
			middleware.RequirePermission(permSvc, "player.network_ban"), playerH.UnbanNetworkPlayer)
		networkGroup.POST("/servers/:id/role",
			middleware.RequirePermission(permSvc, "network.manage"), networkRoutingH.SetServerRole)
		networkGroup.POST("/distribute",
			middleware.RequirePermission(permSvc, "network.manage"), networkRoutingH.Distribute)
	}

	// Nodes — requires admin role, general rate limit
	nodeGroup := v1.Group("/nodes")
	nodeGroup.Use(middleware.RequireIPAllowlist(cfg.AdminIPAllowlist), authRequired, middleware.RequireRole(models.RoleAdmin), generalLimiter)
	{
		nodeGroup.GET("", nodeH.ListNodes)
		nodeGroup.POST("", nodeH.RegisterNode)
		nodeGroup.GET("/cluster-stats", nodeH.GetClusterStats)
		nodeGroup.GET("/:id", nodeH.GetNode)
		nodeGroup.GET("/:id/metrics", nodeH.GetNodeMetrics)
		nodeGroup.GET("/:id/network-stats", nodeH.GetNetworkStats)
		nodeGroup.PATCH("/:id", nodeH.UpdateNode)

		// Delete requires owner role.
		nodeGroup.DELETE("/:id",
			middleware.RequireRole(models.RoleOwner),
			nodeH.DeleteNode,
		)
	}

	// Node daemon routes — authenticated by node bearer token.
	// Separated from the admin node group so daemons don't need user JWTs.
	daemonNodeGroup := v1.Group("/nodes")
	daemonNodeGroup.Use(middleware.DaemonNodeAuth(db))
	{
		// Called by daemon on startup to push real hardware specs.
		daemonNodeGroup.POST("/:id/register", nodeH.DaemonSelfRegister)
		// Called by daemon on every heartbeat tick.
		daemonNodeGroup.POST("/:id/heartbeat", nodeH.NodeHeartbeat)
		// Daemon submits a CSR on first boot; the panel CA signs it (mTLS).
		daemonNodeGroup.POST("/:id/csr", handlers.NewNodeCSRHandler(db, appSettingsSvc).SignCSR)
		// Command queue — daemon polls and acks.
		daemonNodeGroup.GET("/:id/commands/pending", nodeH.GetPendingCommands)
		daemonNodeGroup.POST("/:id/commands/:cmd_id/ack", nodeH.AckCommand)
		// DDoS detection pushed by the daemon's network monitor.
		daemonNodeGroup.POST("/:id/ddos", nodeH.ReportDDoS)
		// SFTP: the node asks before a login and while a session is open.
		daemonNodeGroup.POST("/:id/sftp/auth", sftpH.DaemonAuth)
		daemonNodeGroup.POST("/:id/sftp/session", sftpH.DaemonSessionCheck)
	}

	return r
}

// envSMTPConfig is the SMTP configuration from SMTP_* env vars. It is the
// initial value and the fallback when no settings are stored in the panel.
func envSMTPConfig(cfg *config.Config) alerting.SMTPConfig {
	return alerting.SMTPConfig{
		Host:     cfg.SMTPHost,
		Port:     cfg.SMTPPort,
		Username: cfg.SMTPUser,
		Password: cfg.SMTPPassword,
		From:     cfg.SMTPFrom,
		TLSMode:  cfg.SMTPTLSMode,
	}.Normalize()
}

// corsMiddleware builds a CORS handler from the application configuration.
// If no allowed origins are configured the server defaults to no CORS headers
// (i.e. same-origin only).
func corsMiddleware(cfg *config.Config) gin.HandlerFunc {
	if len(cfg.CORSOrigins) == 0 {
		// No origins configured — install a no-op that just passes through.
		return func(c *gin.Context) { c.Next() }
	}

	corsCfg := cors.DefaultConfig()
	corsCfg.AllowOrigins = cfg.CORSOrigins
	corsCfg.AllowMethods = []string{"GET", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"}
	corsCfg.AllowHeaders = []string{
		"Origin", "Content-Type", "Authorization",
		"X-Request-ID", "X-Real-IP",
	}
	corsCfg.ExposeHeaders = []string{"X-Request-ID"}
	corsCfg.AllowCredentials = true // required for httpOnly cookie flow

	return cors.New(corsCfg)
}
