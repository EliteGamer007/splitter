package handlers

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"splitter/internal/db"
	"strconv"
	"strings"

	"splitter/internal/config"
	"splitter/internal/federation"
	"splitter/internal/models"
	"splitter/internal/repository"
	"splitter/internal/service"

	"github.com/labstack/echo/v4"
)

// PostHandler handles post-related requests
type PostHandler struct {
	postRepo *repository.PostRepository
	userRepo *repository.UserRepository
	cfg      *config.Config
}

// NewPostHandler creates a new PostHandler
func NewPostHandler(postRepo *repository.PostRepository, userRepo *repository.UserRepository, cfg *config.Config) *PostHandler {
	return &PostHandler{
		postRepo: postRepo,
		userRepo: userRepo,
		cfg:      cfg,
	}
}

// CreatePost creates a new post
func (h *PostHandler) CreatePost(c echo.Context) error {
	// Get DID from JWT token (set by auth middleware)
	did, ok := c.Get("did").(string)
	if !ok || did == "" {
		return c.JSON(http.StatusUnauthorized, map[string]string{
			"error": "Unauthorized",
		})
	}

	// Parse multipart form
	// Limit handled by middleware, but good to have fallback checks
	content := c.FormValue("content")
	visibility := c.FormValue("visibility")
	expiresInMinutesRaw := c.FormValue("expires_in_minutes")

	// Handle file upload check first to validate
	file, fileErr := c.FormFile("file")

	// Validate content or media presence
	if len(content) > 500 {
		return c.JSON(http.StatusBadRequest, map[string]string{
			"error": "Content too long (max 500 characters)",
		})
	}
	// Check if both content is empty and no file is provided
	// fileErr will be nil if file exists
	if content == "" && fileErr != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{
			"error": "Either content or media is required",
		})
	}

	// Handle file upload
	var mediaURL string
	var mediaData []byte
	var mediaType string
	if fileErr == nil {
		var err error
		mediaData, mediaType, err = service.ReadAndValidateImage(file, service.MaxImageInput)
		if err != nil {
			return c.JSON(http.StatusBadRequest, map[string]string{"error": err.Error()})
		}

	} else if fileErr != http.ErrMissingFile {
		// Real error occurred
		return c.JSON(http.StatusBadRequest, map[string]string{
			"error": fmt.Sprintf("Failed to process file: %v", fileErr),
		})
	}

	var expiresInMinutes *int
	if expiresInMinutesRaw != "" {
		parsed, parseErr := strconv.Atoi(expiresInMinutesRaw)
		if parseErr != nil || parsed <= 0 {
			return c.JSON(http.StatusBadRequest, map[string]string{
				"error": "expires_in_minutes must be a positive integer",
			})
		}
		if parsed > 10080 {
			return c.JSON(http.StatusBadRequest, map[string]string{
				"error": "expires_in_minutes cannot exceed 10080 (7 days)",
			})
		}
		expiresInMinutes = &parsed
	}

	req := models.PostCreate{
		Content:          content,
		Visibility:       visibility,
		ExpiresInMinutes: expiresInMinutes,
	}

	if err := req.Validate(len(mediaData) > 0); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": err.Error()})
	}
	repo := h.postRepo
	if h.cfg != nil && h.cfg.Federation.Enabled {
		repo = repo.WithPublicDelivery(h.cfg.Federation.URL)
	}
	post, err := repo.CreateWithMedia(c.Request().Context(), did, &req, mediaURL, mediaType, mediaData)
	if err != nil {
		if errors.Is(err, db.ErrStorageQuota) {
			return c.JSON(http.StatusInsufficientStorage, map[string]string{"error": err.Error()})
		}
		return c.JSON(http.StatusInternalServerError, map[string]string{
			"error": "Failed to create post",
		})
	}

	// Restricted content keeps the original audience-specific delivery.
	if h.cfg != nil && h.cfg.Federation.Enabled && post.Visibility != "public" {
		log.Printf("[Federation] Post created by %s, triggering delivery...", did)
		go func() {
			// Fetch user to get username
			user, err := h.userRepo.GetByDID(context.Background(), did)
			if err != nil {
				log.Printf("[Federation] Failed to fetch user %s for delivery: %v", did, err)
				return
			}

			// Construct Actor URI: base_url/ap/users/username
			actorURI := fmt.Sprintf("%s/ap/users/%s", h.cfg.Federation.URL, user.Username)
			log.Printf("[Federation] Building Create activity for %s (post %s)", actorURI, post.ID)

			// Resolve absolute media URL for federation
			mediaURL := ""
			if len(post.Media) > 0 && post.Media[0].MediaURL != "" {
				mu := post.Media[0].MediaURL
				if !strings.HasPrefix(mu, "http") {
					mu = strings.TrimRight(h.cfg.Federation.URL, "/") + mu
				}
				mediaURL = mu
			}

			// Build Create activity
			activity := federation.BuildCreateNoteActivity(actorURI, post.ID, post.Content, post.CreatedAt, mediaURL, "")

			// Deliver to followers
			federation.DeliverPostToAudience(activity, did, post.Visibility)
		}()
	}

	// Actual public @split mentions may schedule one bounded configured AI reply.
	if post.Visibility == "public" {
		service.CheckAndHandleSplitBot(post.Content, post.ID, nil, h.cfg, repository.NewReplyRepository())
	}

	return c.JSON(http.StatusCreated, post)
}

// GetPost retrieves a post by ID
func (h *PostHandler) GetPost(c echo.Context) error {
	postID := c.Param("id")
	if postID == "" {
		return c.JSON(http.StatusBadRequest, map[string]string{
			"error": "Invalid post ID",
		})
	}

	post, err := h.postRepo.GetByIDForViewer(c.Request().Context(), postID, viewerDID(c))
	if err != nil {
		return c.JSON(http.StatusNotFound, map[string]string{
			"error": "Post not found",
		})
	}

	if h.cfg != nil {
		remote, err := repository.RemoteReplyCount(c.Request().Context(), postID, viewerDID(c), h.cfg.Federation.URL)
		if err != nil {
			return c.JSON(http.StatusInternalServerError, map[string]string{"error": "Could not count thread replies"})
		}
		post.DirectReplyCount += remote
		post.TotalReplyCount += remote
	}
	if post.InReplyToURI != "" {
		post.ParentContext = h.resolveParentContext(c.Request().Context(), post.InReplyToURI, viewerDID(c))
	}

	return c.JSON(http.StatusOK, post)
}

// FetchThreadContext actively pulls missing remote parent context for a thread.
// POST /api/v1/posts/:id/fetch-context
func (h *PostHandler) FetchThreadContext(c echo.Context) error {
	postID := c.Param("id")
	if postID == "" {
		return c.JSON(http.StatusBadRequest, map[string]string{
			"error": "Invalid post ID",
		})
	}

	post, err := h.postRepo.GetByIDForViewer(c.Request().Context(), postID, viewerDID(c))
	if err != nil {
		return c.JSON(http.StatusNotFound, map[string]string{
			"error": "Post not found",
		})
	}

	if post.InReplyToURI == "" {
		return c.JSON(http.StatusOK, map[string]interface{}{
			"message":        "Post has no parent context",
			"fetched_count":  0,
			"post":           post,
			"parent_context": nil,
		})
	}

	currentParentURI := post.InReplyToURI
	fetchedCount := 0
	var parentContext *models.ParentContextInfo

	// Walk up the ancestor chain to opportunistically hydrate remote context.
	for i := 0; i < 8 && currentParentURI != ""; i++ {
		resolved := h.resolveParentContext(c.Request().Context(), currentParentURI, viewerDID(c))
		parentContext = resolved
		if resolved == nil || resolved.Status != "available" || resolved.Post == nil {
			break
		}

		fetchedCount++

		if strings.TrimSpace(resolved.Post.OriginalPostURI) == "" {
			break
		}

		cachedParent, getErr := h.postRepo.GetByOriginalURI(c.Request().Context(), resolved.Post.OriginalPostURI)
		if getErr != nil || cachedParent == nil || strings.TrimSpace(cachedParent.InReplyToURI) == "" {
			break
		}

		currentParentURI = cachedParent.InReplyToURI
	}

	refreshedPost, err := h.postRepo.GetByIDForViewer(c.Request().Context(), postID, viewerDID(c))
	if err == nil && refreshedPost.InReplyToURI != "" {
		refreshedPost.ParentContext = h.resolveParentContext(c.Request().Context(), refreshedPost.InReplyToURI, viewerDID(c))
		return c.JSON(http.StatusOK, map[string]interface{}{
			"message":        "Thread context fetched",
			"fetched_count":  fetchedCount,
			"post":           refreshedPost,
			"parent_context": refreshedPost.ParentContext,
		})
	}

	return c.JSON(http.StatusOK, map[string]interface{}{
		"message":        "Thread context fetch completed",
		"fetched_count":  fetchedCount,
		"post":           post,
		"parent_context": parentContext,
	})
}

func (h *PostHandler) resolveParentContext(ctx context.Context, parentURI, viewer string) *models.ParentContextInfo {
	if parentURI == "" {
		return nil
	}

	// Resolve local references through the same audience check as a direct read.
	if h.cfg != nil && strings.HasPrefix(parentURI, strings.TrimRight(h.cfg.Federation.URL, "/")+"/posts/") {
		id := strings.TrimPrefix(parentURI, strings.TrimRight(h.cfg.Federation.URL, "/")+"/posts/")
		parent, err := h.postRepo.GetByIDForViewer(ctx, id, viewer)
		if err != nil {
			return &models.ParentContextInfo{Status: "missing", URI: parentURI, Message: "Parent post unavailable"}
		}
		return &models.ParentContextInfo{Status: "available", Source: "local", URI: parentURI, Post: summarizeParentPost(parent)}
	}
	if cachedParent, err := h.postRepo.GetByOriginalURI(ctx, parentURI); err == nil && cachedParent != nil {
		allowed, err := h.postRepo.CanView(ctx, cachedParent.ID, viewer)
		if err != nil || !allowed {
			return &models.ParentContextInfo{Status: "missing", URI: parentURI, Message: "Parent post unavailable"}
		}

		return &models.ParentContextInfo{
			Status: "available",
			Source: "cache",
			URI:    parentURI,
			Post:   summarizeParentPost(cachedParent),
		}
	}

	note, err := federation.FetchRemoteNote(parentURI)
	if err != nil {
		return &models.ParentContextInfo{
			Status:  "missing",
			URI:     parentURI,
			Message: "Parent post could not be fetched",
		}
	}

	if note == nil || note.Deleted {
		return &models.ParentContextInfo{
			Status:  "missing",
			URI:     parentURI,
			Message: "Parent post is missing or deleted",
		}
	}

	if note.AttributedTo != "" {
		_, _ = federation.EnsureRemoteUser(ctx, note.AttributedTo)
	}

	cachedParent, cacheErr := h.postRepo.CreateRemoteCachedPost(
		ctx,
		note.AttributedTo,
		note.Content,
		note.ID,
		note.InReplyTo,
		note.PublishedAt,
	)
	if cacheErr != nil || cachedParent == nil {
		return &models.ParentContextInfo{
			Status:  "missing",
			URI:     parentURI,
			Message: "Parent post fetch succeeded but cache failed",
		}
	}

	return &models.ParentContextInfo{
		Status: "available",
		Source: "remote_fetch",
		URI:    parentURI,
		Post:   summarizeParentPost(cachedParent),
	}
}

func summarizeParentPost(post *models.Post) *models.ParentPostSummary {
	if post == nil {
		return nil
	}

	return &models.ParentPostSummary{
		ID:              post.ID,
		AuthorDID:       post.AuthorDID,
		Username:        post.Username,
		AvatarURL:       post.AvatarURL,
		Content:         post.Content,
		IsRemote:        post.IsRemote,
		OriginalPostURI: post.OriginalPostURI,
		CreatedAt:       post.CreatedAt,
	}
}

// GetUserPosts retrieves all posts by a specific user (by DID)
func (h *PostHandler) GetUserPosts(c echo.Context) error {
	authorDID := c.Param("did")
	if authorDID == "" {
		return c.JSON(http.StatusBadRequest, map[string]string{
			"error": "Invalid user DID",
		})
	}

	// Parse pagination parameters
	limit := 20
	offset := 0
	if l := c.QueryParam("limit"); l != "" {
		if parsed, err := strconv.Atoi(l); err == nil && parsed > 0 {
			if parsed > 50 {
				parsed = 50
			}
			limit = parsed
		}
	}
	if o := c.QueryParam("offset"); o != "" {
		if parsed, err := strconv.Atoi(o); err == nil && parsed >= 0 {
			offset = parsed
		}
	}

	posts, err := h.postRepo.GetByAuthorDIDForViewer(c.Request().Context(), authorDID, viewerDID(c), limit, offset)
	if err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]string{
			"error": "Failed to retrieve posts",
		})
	}

	return c.JSON(http.StatusOK, posts)
}

// GetFeed retrieves the authenticated user's feed
func (h *PostHandler) GetFeed(c echo.Context) error {
	// Get DID from JWT token
	did, ok := c.Get("did").(string)
	if !ok || did == "" {
		// Return public feed for unauthenticated users
		return h.GetPublicFeed(c)
	}

	// Parse pagination parameters
	limit := 20
	offset := 0
	if l := c.QueryParam("limit"); l != "" {
		if parsed, err := strconv.Atoi(l); err == nil && parsed > 0 {
			if parsed > 50 {
				parsed = 50
			}
			limit = parsed
		}
	}
	if o := c.QueryParam("offset"); o != "" {
		if parsed, err := strconv.Atoi(o); err == nil && parsed >= 0 {
			offset = parsed
		}
	}

	posts, err := h.postRepo.GetFeed(c.Request().Context(), did, limit, offset)
	if err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]string{
			"error": "Failed to retrieve feed",
		})
	}

	return c.JSON(http.StatusOK, posts)
}

// GetPublicFeed retrieves public posts for unauthenticated users or authenticated users viewing public timeline
func (h *PostHandler) GetPublicFeed(c echo.Context) error {
	// Parse pagination parameters
	limit := 20
	offset := 0
	if l := c.QueryParam("limit"); l != "" {
		if parsed, err := strconv.Atoi(l); err == nil && parsed > 0 {
			if parsed > 50 {
				parsed = 50
			}
			limit = parsed
		}
	}
	if o := c.QueryParam("offset"); o != "" {
		if parsed, err := strconv.Atoi(o); err == nil && parsed >= 0 {
			offset = parsed
		}
	}

	// Check if user is authenticated to include liked status
	userDID, _ := c.Get("did").(string)

	localOnly := false
	if localParam := c.QueryParam("local_only"); localParam == "true" || localParam == "1" {
		localOnly = true
	}

	posts, err := h.postRepo.GetPublicFeedWithUser(c.Request().Context(), userDID, limit, offset, localOnly)
	if err != nil {
		c.Logger().Errorf("Failed to retrieve public feed: %v", err)
		return c.JSON(http.StatusInternalServerError, map[string]string{
			"error": "Failed to retrieve public feed",
		})
	}

	return c.JSON(http.StatusOK, posts)
}

// UpdatePost updates a post
func (h *PostHandler) UpdatePost(c echo.Context) error {
	// Get DID from JWT token
	did, ok := c.Get("did").(string)
	if !ok || did == "" {
		return c.JSON(http.StatusUnauthorized, map[string]string{
			"error": "Unauthorized",
		})
	}

	postID := c.Param("id")
	if postID == "" {
		return c.JSON(http.StatusBadRequest, map[string]string{
			"error": "Invalid post ID",
		})
	}

	var req models.PostUpdate
	if err := c.Bind(&req); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{
			"error": "Invalid request body",
		})
	}

	post, err := h.postRepo.Update(c.Request().Context(), postID, did, &req)
	if err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]string{
			"error": "Failed to update post",
		})
	}

	return c.JSON(http.StatusOK, post)
}

// DeletePost deletes a post
func (h *PostHandler) DeletePost(c echo.Context) error {
	// Get DID from JWT token
	did, ok := c.Get("did").(string)
	if !ok || did == "" {
		return c.JSON(http.StatusUnauthorized, map[string]string{
			"error": "Unauthorized",
		})
	}

	postID := c.Param("id")
	if postID == "" {
		return c.JSON(http.StatusBadRequest, map[string]string{
			"error": "Invalid post ID",
		})
	}

	// Check if user is admin or moderator - they can delete any post
	current, err := h.userRepo.GetByDID(c.Request().Context(), did)
	if err != nil || current.IsSuspended {
		return c.JSON(http.StatusForbidden, map[string]string{"error": "Account unavailable"})
	}
	isAdmin := current.Role == "admin" || current.Role == "moderator"

	meta, _ := h.postRepo.GetFederationMeta(c.Request().Context(), postID)

	if err := h.postRepo.Delete(c.Request().Context(), postID, did, isAdmin); err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]string{
			"error": "Failed to delete post",
		})
	}

	if h.cfg.Federation.Enabled && !isAdmin {
		if user, err := h.userRepo.GetByDID(c.Request().Context(), did); err == nil && user != nil {
			actorURI := fmt.Sprintf("%s/ap/users/%s", h.cfg.Federation.URL, user.Username)
			objectURI := fmt.Sprintf("%s/posts/%s", h.cfg.Federation.URL, postID)
			if meta != nil && meta.OriginalPostURI != "" {
				objectURI = meta.OriginalPostURI
			}

			deleteActivity := federation.BuildDeleteActivity(actorURI, objectURI)
			go federation.DeliverToFollowers(deleteActivity, did)
		}
	}

	return c.JSON(http.StatusOK, map[string]string{
		"message": "Post deleted successfully",
	})
}

func viewerDID(c echo.Context) string { did, _ := c.Get("did").(string); return did }
