package server

import (
	"context"
	"log"
	"os"
	"splitter/internal/db"
	"strings"
	"time"

	"splitter/internal/config"
	"splitter/internal/federation"
	"splitter/internal/handlers"
	"splitter/internal/middleware"
	"splitter/internal/repository"
	"splitter/internal/service"

	govalidator "github.com/go-playground/validator/v10"
	"github.com/labstack/echo/v4"
	echomiddleware "github.com/labstack/echo/v4/middleware"
)

// Server wraps the Echo server
type Server struct {
	echo *echo.Echo
	cfg  *config.Config
}

// NewServer creates a new server instance
func NewServer(cfg *config.Config) *Server {
	e := echo.New()
	e.Server.ReadHeaderTimeout = 5 * time.Second
	e.Server.ReadTimeout = 30 * time.Second
	e.Server.WriteTimeout = 45 * time.Second
	e.Server.IdleTimeout = 60 * time.Second
	e.Validator = &CustomValidator{validator: govalidator.New()}

	// Initialize repositories
	userRepo := repository.NewUserRepository()
	postRepo := repository.NewPostRepository()
	followRepo := repository.NewFollowRepository()
	interactionRepo := repository.NewInteractionRepository()
	messageRepo := repository.NewMessageRepository()
	storyRepo := repository.NewStoryRepository()

	// Initialize handlers
	authHandler := handlers.NewAuthHandler(userRepo, cfg)
	userHandler := handlers.NewUserHandler(userRepo, cfg)
	postHandler := handlers.NewPostHandler(postRepo, userRepo, cfg)
	mediaHandler := handlers.NewMediaHandler(postRepo)
	followHandler := handlers.NewFollowHandler(followRepo, userRepo, cfg)
	interactionHandler := handlers.NewInteractionHandler(interactionRepo, userRepo, postRepo, cfg)
	adminHandler := handlers.NewAdminHandler(userRepo)
	messageHandler := handlers.NewMessageHandler(messageRepo, userRepo, cfg)
	replyHandler := handlers.NewReplyHandler(cfg, userRepo)
	hashtagHandler := handlers.NewHashtagHandler(postRepo)

	storyService := service.NewStoryService(storyRepo)
	storyHandler := handlers.NewStoryHandler(storyService)

	// Story cleanup worker disabled for portfolio mode to avoid background DB churn
	// worker.StartStoryCleanup(storyRepo)

	// Federation handlers
	webfingerHandler := handlers.NewWebFingerHandler(userRepo, cfg)
	actorHandler := handlers.NewActorHandler(userRepo, cfg)
	inboxHandler := handlers.NewInboxHandler(userRepo, messageRepo, cfg)
	outboxHandler := handlers.NewOutboxHandler(userRepo, cfg)
	federationHandler := handlers.NewFederationHandler(userRepo, cfg)

	// Initialize federation keys if federation is enabled
	if cfg.Federation.Enabled {
		if err := federation.EnsureInstanceKeys(cfg.Federation.Domain); err != nil {
			log.Printf("[Federation] WARNING: Failed to initialize keys: %v", err)
		} else {
			log.Printf("[Federation] Initialized for domain '%s' at %s", cfg.Federation.Domain, cfg.Federation.URL)
		}
	}

	// Global middleware
	e.Use(echomiddleware.Logger())
	e.Use(echomiddleware.Recover())
	e.Use(echomiddleware.ContextTimeoutWithConfig(echomiddleware.ContextTimeoutConfig{Timeout: 12 * time.Second, Skipper: func(c echo.Context) bool { return c.Path() == "/api/v1/admin/delivery-stream" }}))
	e.Use(echomiddleware.BodyLimit("6M")) // Limit body size to 6MB (allow overhead for 5MB file)
	// CORS: use CORS_ORIGINS env var if set, otherwise default to localhost
	corsOrigins := []string{
		"http://localhost:3000", "http://127.0.0.1:3000",
		"http://localhost:3001", "http://127.0.0.1:3001",
		"http://localhost:3017", "http://127.0.0.1:3017", "http://127.0.0.1:3100",
		"http://localhost:8000", "http://localhost:8001",
	}
	if extra := os.Getenv("CORS_ORIGINS"); extra != "" {
		for _, o := range strings.Split(extra, ",") {
			if trimmed := strings.TrimSpace(o); trimmed != "" {
				corsOrigins = append(corsOrigins, trimmed)
			}
		}
	}
	log.Printf("CORS allowed origins: %v", corsOrigins)
	e.Use(echomiddleware.CORSWithConfig(echomiddleware.CORSConfig{
		AllowOrigins:     corsOrigins,
		AllowMethods:     []string{echo.GET, echo.POST, echo.PUT, echo.DELETE, echo.OPTIONS},
		AllowHeaders:     []string{echo.HeaderOrigin, echo.HeaderContentType, echo.HeaderAuthorization, "Signature", "Date", "Digest"},
		AllowCredentials: true,
		ExposeHeaders:    []string{"X-Next-Offset"},
	}))

	// Static routes (legacy uploads fallback)
	e.GET("/uploads/posts/*", mediaHandler.GetLegacyPostMedia, middleware.OptionalAuthMiddleware(cfg.JWT.Secret))
	e.GET("/uploads/stories/*", storyHandler.GetLegacyStoryMedia, middleware.OptionalAuthMiddleware(cfg.JWT.Secret))
	// Media routes for stories
	e.GET("/media/*", mediaHandler.GetLegacyPostMedia, middleware.OptionalAuthMiddleware(cfg.JWT.Secret))

	// Routes
	setupRoutes(e, cfg, authHandler, userHandler, postHandler, mediaHandler, followHandler, interactionHandler, adminHandler, messageHandler, replyHandler, hashtagHandler, webfingerHandler, actorHandler, inboxHandler, outboxHandler, federationHandler, storyHandler)

	return &Server{
		echo: e,
		cfg:  cfg,
	}
}

// setupRoutes registers all application routes
func setupRoutes(
	e *echo.Echo,
	cfg *config.Config,
	authHandler *handlers.AuthHandler,
	userHandler *handlers.UserHandler,
	postHandler *handlers.PostHandler,
	mediaHandler *handlers.MediaHandler,
	followHandler *handlers.FollowHandler,
	interactionHandler *handlers.InteractionHandler,
	adminHandler *handlers.AdminHandler,
	messageHandler *handlers.MessageHandler,
	replyHandler *handlers.ReplyHandler,
	hashtagHandler *handlers.HashtagHandler,
	webfingerHandler *handlers.WebFingerHandler,
	actorHandler *handlers.ActorHandler,
	inboxHandler *handlers.InboxHandler,
	outboxHandler *handlers.OutboxHandler,
	federationHandler *handlers.FederationHandler,
	storyHandler *handlers.StoryHandler,
) {
	// API v1 group
	api := e.Group("/api/v1")

	// Health check
	api.GET("/health", func(c echo.Context) error {
		return c.JSON(200, map[string]string{
			"status": "ok",
		})
	})

	api.GET("/status", func(c echo.Context) error {
		version := os.Getenv("APP_VERSION")
		if version == "" {
			version = os.Getenv("RENDER_GIT_COMMIT")
		}
		if version == "" {
			version = "development"
		}
		return c.JSON(200, map[string]interface{}{"version": version, "federation_enabled": cfg.Federation.Enabled, "instance": cfg.Federation.Domain, "image_input_bytes": service.MaxImageInput, "split_bot": service.SplitBotCapability(cfg)})
	})
	api.GET("/ready", func(c echo.Context) error {
		c.Response().Header().Set("Cache-Control", "no-store")
		if db.GetDB() == nil {
			return c.JSON(503, map[string]string{"status": "unavailable"})
		}
		ctx, cancel := context.WithTimeout(c.Request().Context(), 1500*time.Millisecond)
		defer cancel()
		if err := db.GetDB().Ping(ctx); err != nil {
			return c.JSON(503, map[string]string{"status": "unavailable"})
		}
		return c.JSON(200, map[string]string{"status": "ready"})
	})

	// Auth routes (public)
	auth := api.Group("/auth")
	auth.POST("/register", authHandler.Register)      // Register with username/email/password
	auth.POST("/login", authHandler.Login)            // Login with username/email + password
	auth.POST("/challenge", authHandler.GetChallenge) // Get challenge nonce for DID login (optional)
	auth.POST("/verify", authHandler.VerifyChallenge) // Verify signed challenge and get JWT (optional)

	// Auth routes (authenticated) â€” key management
	authAuth := api.Group("/auth")
	authAuth.Use(middleware.AuthMiddleware(cfg.JWT.Secret))
	authAuth.POST("/register-key", authHandler.RegisterKey)   // Set initial public key (password-only users)
	authAuth.POST("/rotate-key", authHandler.RotateKey)       // Rotate Ed25519 signing key (Story 4.3)
	authAuth.POST("/revoke-key", authHandler.RevokeKey)       // Manually revoke current signing key
	authAuth.GET("/key-history", authHandler.GetKeyHistory)   // View key rotation history
	authAuth.GET("/revoked-keys", authHandler.GetRevokedKeys) // Own revocation list (authenticated)
	authAuth.POST("/devices/request", authHandler.RequestDeviceKey)
	authAuth.POST("/devices/:deviceId/approve", authHandler.ApproveDeviceKey)
	authAuth.GET("/devices", authHandler.ListDeviceKeys)

	// Public revocation endpoints â€” no auth required (for federation)
	api.GET("/auth/check-key", authHandler.CheckKeyRevocation)           // GET /api/v1/auth/check-key?key=<b64>
	api.GET("/dids/:did/revoked-keys", authHandler.GetPublicRevokedKeys) // Per-DID revocation list
	api.GET("/dids/:did/device-keys", authHandler.GetPublicDeviceKeys)

	// User routes
	users := api.Group("/users")
	users.GET("/:id", userHandler.GetProfile)      // Public - view any user profile by UUID
	users.GET("/did", userHandler.GetProfileByDID) // Public - view user profile by DID
	users.GET("/:id/avatar", userHandler.GetAvatar)

	// Protected user routes (require authentication)
	usersAuth := api.Group("/users")
	usersAuth.Use(middleware.AuthMiddleware(cfg.JWT.Secret))
	usersAuth.GET("/me", userHandler.GetCurrentUser)
	usersAuth.PUT("/me", userHandler.UpdateProfile)
	usersAuth.POST("/me/avatar", userHandler.UploadAvatar)
	usersAuth.PUT("/me/encryption-key", userHandler.UpdateEncryptionKey) // Add encryption key for existing users
	usersAuth.DELETE("/me", userHandler.DeleteAccount)
	// Circle (close friends) endpoints
	usersAuth.GET("/me/follow-requests", followHandler.GetFollowRequests)
	usersAuth.POST("/me/follow-requests/:id/accept", followHandler.AcceptFollowRequest)
	usersAuth.DELETE("/me/follow-requests/:id", followHandler.RejectFollowRequest)
	usersAuth.GET("/:id/follow-status", followHandler.GetFollowStatus)
	usersAuth.GET("/me/circle", userHandler.GetCircle)
	usersAuth.POST("/me/circle/:id", userHandler.AddToCircle)
	usersAuth.DELETE("/me/circle/:id", userHandler.RemoveFromCircle)
	usersAuth.GET("/me/circle/:id/check", userHandler.IsInCircle)

	// Media routes
	api.GET("/media/:id/content", mediaHandler.GetMediaContent, middleware.OptionalAuthMiddleware(cfg.JWT.Secret), handlers.FederationViewer(cfg))
	api.GET("/media/:id", mediaHandler.GetMediaContent, middleware.OptionalAuthMiddleware(cfg.JWT.Secret), handlers.FederationViewer(cfg))

	// Post routes
	posts := api.Group("/posts")
	posts.Use(middleware.OptionalAuthMiddleware(cfg.JWT.Secret))
	posts.GET("/:id", postHandler.GetPost)            // Public - view any post
	posts.GET("/user/:did", postHandler.GetUserPosts) // Public - view user's posts by DID
	posts.GET("/public", postHandler.GetPublicFeed)   // Public - get public feed

	// Protected post routes (require authentication)
	postsAuth := api.Group("/posts")
	postsAuth.Use(middleware.AuthMiddleware(cfg.JWT.Secret))
	postsAuth.POST("", postHandler.CreatePost)
	postsAuth.GET("/feed", postHandler.GetFeed)
	postsAuth.POST("/:id/fetch-context", postHandler.FetchThreadContext)
	postsAuth.PUT("/:id", postHandler.UpdatePost)
	postsAuth.DELETE("/:id", postHandler.DeletePost)
	postsAuth.POST("/:id/report", adminHandler.ReportPost)   // Report a post (triggers AI screen)
	postsAuth.POST("/:id/appeal", adminHandler.SubmitAppeal) // Appeal an AI-actioned removal
	// Replies (Authenticated)
	postsAuth.POST("/:id/replies", replyHandler.CreateReply)

	// Follow routes (require authentication)
	followAuth := api.Group("/users")
	followAuth.Use(middleware.AuthMiddleware(cfg.JWT.Secret))
	followAuth.POST("/:id/follow", followHandler.FollowUser)
	followAuth.DELETE("/:id/follow", followHandler.UnfollowUser)

	// Public follow info
	users.GET("/:id/followers", followHandler.GetFollowers)
	users.GET("/:id/following", followHandler.GetFollowing)
	users.GET("/:id/stats", followHandler.GetFollowStats)

	// Post interaction routes (require authentication)
	interactionAuth := api.Group("/posts")
	interactionAuth.Use(middleware.AuthMiddleware(cfg.JWT.Secret))
	interactionAuth.POST("/:id/like", interactionHandler.LikePost)
	interactionAuth.DELETE("/:id/like", interactionHandler.UnlikePost)
	interactionAuth.POST("/:id/repost", interactionHandler.RepostPost)
	interactionAuth.DELETE("/:id/repost", interactionHandler.UnrepostPost)
	interactionAuth.POST("/:id/bookmark", interactionHandler.BookmarkPost)
	interactionAuth.DELETE("/:id/bookmark", interactionHandler.UnbookmarkPost)

	// Bookmarks
	usersAuth.GET("/me/bookmarks", interactionHandler.GetBookmarks)

	// Replies
	posts.GET("/:id/replies", replyHandler.GetReplies)

	// Hashtag routes (public, with optional auth for user context)
	hashtags := api.Group("/hashtags")
	hashtags.Use(middleware.OptionalAuthMiddleware(cfg.JWT.Secret))
	hashtags.GET("/trending", hashtagHandler.GetTrendingHashtags)
	hashtags.GET("/search", hashtagHandler.SearchHashtags)
	hashtags.GET("/tag/:tag", hashtagHandler.GetPostsByHashtag)

	// Search users (authenticated)
	usersAuth.GET("/search", adminHandler.SearchUsers)

	// Message routes (require authentication)
	messagesAuth := api.Group("/messages")
	messagesAuth.Use(middleware.AuthMiddleware(cfg.JWT.Secret))
	messagesAuth.GET("/threads", messageHandler.GetThreads)
	messagesAuth.GET("/threads/:threadId", messageHandler.GetMessages)
	messagesAuth.POST("/send", messageHandler.SendMessage)
	messagesAuth.POST("/sync", messageHandler.SyncOfflineMessages)
	messagesAuth.POST("/conversation/:userId", messageHandler.StartConversation)
	messagesAuth.POST("/threads/:threadId/read", messageHandler.MarkAsRead)
	messagesAuth.DELETE("/:messageId", messageHandler.DeleteMessage) // Delete message (3-hour window)
	messagesAuth.PUT("/:messageId", messageHandler.EditMessage)      // Edit message (3-hour window)

	// Moderation request (authenticated users)
	usersAuth.POST("/me/request-moderation", adminHandler.RequestModeration)

	// Admin routes (require authentication + admin role)
	admin := api.Group("/admin")
	admin.Use(middleware.AuthMiddleware(cfg.JWT.Secret))
	admin.Use(middleware.RequireModOrAdmin)
	admin.GET("/users", adminHandler.GetAllUsers)
	admin.GET("/users/suspended", adminHandler.GetSuspendedUsers)
	admin.GET("/moderation-requests", adminHandler.GetModerationRequests)
	admin.POST("/moderation-requests/:id/approve", adminHandler.ApproveModerationRequest)
	admin.POST("/moderation-requests/:id/reject", adminHandler.RejectModerationRequest)
	admin.GET("/moderation-queue", adminHandler.GetModerationQueue)
	admin.POST("/moderation-queue/:id/approve", adminHandler.ApproveModerationItem)
	admin.POST("/moderation-queue/:id/remove", adminHandler.RemoveModerationContent)
	admin.POST("/users/:id/warn", adminHandler.WarnUser)
	admin.POST("/domains/block", adminHandler.BlockDomain)
	admin.GET("/domains/blocked", adminHandler.GetBlockedDomains)
	admin.DELETE("/domains/:domain/block", adminHandler.UnblockDomain)
	admin.PUT("/users/:id/role", adminHandler.UpdateUserRole)
	admin.POST("/users/:id/suspend", adminHandler.SuspendUser)
	admin.POST("/users/:id/unsuspend", adminHandler.UnsuspendUser)
	admin.GET("/actions", adminHandler.GetAdminActions)
	admin.GET("/delivery-stream", adminHandler.DeliveryStream(cfg.Worker.MaxRetryCount))
	admin.GET("/federation-inspector", adminHandler.GetFederationInspector)
	admin.GET("/federation/reputation", adminHandler.GetInstanceReputation)
	admin.GET("/federation/network", adminHandler.GetFederationNetwork)
	admin.GET("/messaging-security", adminHandler.GetMessagingSecurity)
	admin.GET("/ai-actions", adminHandler.GetAIActionsQueue)       // AI-auto-removed content
	admin.GET("/appeals", adminHandler.GetAppeals)                 // User appeals queue
	admin.POST("/appeals/:id/resolve", adminHandler.ResolveAppeal) // Resolve an appeal
	admin.POST("/users/:id/ban", adminHandler.BanUser)             // Permanently ban user

	// ============================================================
	// FEDERATION ROUTES
	// ============================================================

	// WebFinger & ActivityPub (public, no auth)
	e.GET("/.well-known/webfinger", webfingerHandler.Handle)
	e.GET("/posts/:id", postHandler.GetActivityPubPost, middleware.OptionalAuthMiddleware(cfg.JWT.Secret), handlers.FederationViewer(cfg))
	e.GET("/ap/users/:username", actorHandler.GetActor)          // ActivityPub Actor
	e.POST("/ap/users/:username/inbox", inboxHandler.Handle)     // Receive activities (per-user)
	e.POST("/ap/shared-inbox", inboxHandler.Handle)              // Shared inbox (federation)
	e.GET("/ap/users/:username/outbox", outboxHandler.GetOutbox) // List activities

	// Federation API (public, no auth required for cross-instance discovery)
	fed := api.Group("/federation")
	fed.GET("/users", federationHandler.SearchRemoteUsers)        // Search remote users
	fed.GET("/timeline", federationHandler.GetFederatedTimeline)  // Federated timeline
	fed.GET("/all-users", federationHandler.GetAllFederatedUsers) // All users across instances
	fed.GET("/public-users", federationHandler.GetPublicUserList) // Public user list for federation
	fed.GET("/health", federationHandler.GetFederationHealth)     // Peer health status
	fed.GET("/migrations", federationHandler.GetMigrationStatus)  // User migration status

	// Federation API (authenticated)
	fedAuth := api.Group("/federation")
	fedAuth.Use(middleware.AuthMiddleware(cfg.JWT.Secret))
	fedAuth.POST("/follow", federationHandler.FollowRemoteUser) // Follow remote user

	// ============================================================
	// STORY ROUTES
	// ============================================================

	// Story routes
	story := api.Group("/stories")

	story.GET("", storyHandler.GetStories, middleware.OptionalAuthMiddleware(cfg.JWT.Secret))

	// Fetch story feed
	story.GET("/feed", storyHandler.GetStoryFeed, middleware.OptionalAuthMiddleware(cfg.JWT.Secret))

	// Upload story
	story.POST("", storyHandler.CreateStory, middleware.AuthMiddleware(cfg.JWT.Secret))

	// Delete story
	story.DELETE("/:id", storyHandler.DeleteStory, middleware.AuthMiddleware(cfg.JWT.Secret))

	// Record story view
	story.POST("/:id/view", storyHandler.ViewStory, middleware.AuthMiddleware(cfg.JWT.Secret))

	// Serve story media
	api.GET("/stories/:id/media", storyHandler.GetStoryMedia, middleware.OptionalAuthMiddleware(cfg.JWT.Secret))
}

// Start starts the HTTP server
func (s *Server) Start(address string) error {
	return s.echo.Start(address)
}

// Shutdown gracefully shuts down the server
func (s *Server) Shutdown() error {
	return s.echo.Close()
}

// Echo returns the underlying Echo instance (for testing)
func (s *Server) Echo() *echo.Echo {
	return s.echo
}
