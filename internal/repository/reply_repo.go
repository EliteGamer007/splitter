package repository

import (
	"context"
	"fmt"
	"strings"

	"splitter/internal/db"
	"splitter/internal/federation"
	"splitter/internal/models"

	"github.com/jackc/pgx/v5"
)

// ReplyRepository handles database operations for replies
type ReplyRepository struct{ publicOrigin string }

// WithPublicDelivery enables atomic Create delivery on this copy only.
func (r ReplyRepository) WithPublicDelivery(origin string) *ReplyRepository {
	r.publicOrigin = origin
	return &r
}

// NewReplyRepository creates a new ReplyRepository
func NewReplyRepository() *ReplyRepository {
	return &ReplyRepository{}
}

// Create creates a new reply and updates counters
func (r *ReplyRepository) Create(ctx context.Context, authorDID string, reply *models.ReplyCreate, depth int) (*models.Reply, error) {
	tx, err := db.GetDB().Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer tx.Rollback(ctx)

	// Insert Reply
	query := `
		INSERT INTO replies (post_id, parent_id, author_did, content, depth)
		SELECT $1::uuid, $2::uuid, $3, $4, $5 FROM posts p WHERE p.id=$1 AND ` + postVisibilitySQL("p", "$3") + ` AND ($2::uuid IS NULL OR EXISTS(SELECT 1 FROM replies parent WHERE parent.id=$2 AND parent.post_id=$1 AND parent.deleted_at IS NULL))
		RETURNING id, post_id, parent_id, author_did, content, depth, likes_count, direct_reply_count, total_reply_count, created_at, updated_at
	`
	var newReply models.Reply
	err = tx.QueryRow(ctx, query,
		reply.PostID,
		reply.ParentID,
		authorDID,
		reply.Content,
		depth,
	).Scan(
		&newReply.ID,
		&newReply.PostID,
		&newReply.ParentID,
		&newReply.AuthorDID,
		&newReply.Content,
		&newReply.Depth,
		&newReply.LikesCount,
		&newReply.DirectReplyCount,
		&newReply.TotalReplyCount,
		&newReply.CreatedAt,
		&newReply.UpdatedAt,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create reply: %w", err)
	}

	// Update Root Post Counters (Always increment total_reply_count for the root post)
	// If depth is 1 (reply to post), we also increment direct_reply_count
	if depth == 1 {
		_, err = tx.Exec(ctx, `
			UPDATE posts 
			SET direct_reply_count = direct_reply_count + 1, 
			    total_reply_count = total_reply_count + 1 
			WHERE id = $1`, reply.PostID)
	} else {
		_, err = tx.Exec(ctx, `
			UPDATE posts 
			SET total_reply_count = total_reply_count + 1 
			WHERE id = $1`, reply.PostID)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to update post counters: %w", err)
	}

	// Update Parent Reply Counters (if parent is a reply)
	if reply.ParentID != nil {
		// Increment direct and total count for immediate parent
		_, err = tx.Exec(ctx, `
			UPDATE replies 
			SET direct_reply_count = direct_reply_count + 1, 
			    total_reply_count = total_reply_count + 1 
			WHERE id = $1`, *reply.ParentID)
		if err != nil {
			return nil, fmt.Errorf("failed to update parent reply counters: %w", err)
		}

		// Propagate total_reply_count update to all ancestors (excluding the immediate parent which is already done)
		// We can find ancestors by traversing up. Since max depth is 3, this loop is short.
		// Immediate parent is already updated. We need to update *its* parent, and so on, until we hit a top-level reply (parent_id is null).
		// Note: The root post is already updated above.

		currentParentID := *reply.ParentID
		for {
			var grandparentID *string
			err := tx.QueryRow(ctx, "SELECT parent_id FROM replies WHERE id = $1", currentParentID).Scan(&grandparentID)
			if err != nil {
				if err == pgx.ErrNoRows {
					break // Should not happen if foreign keys are correct
				}
				return nil, fmt.Errorf("failed to fetch ancestor: %w", err)
			}

			if grandparentID == nil {
				break // Reached top-level reply
			}

			// Update ancestor
			_, err = tx.Exec(ctx, `UPDATE replies SET total_reply_count = total_reply_count + 1 WHERE id = $1`, *grandparentID)
			if err != nil {
				return nil, fmt.Errorf("failed to update ancestor counters: %w", err)
			}

			currentParentID = *grandparentID
		}
	}

	queued := false
	if r.publicOrigin != "" {
		queued, err = federation.QueuePublicNote(ctx, tx, r.publicOrigin, authorDID, newReply.PostID, newReply.ID, newReply.Content, "", newReply.CreatedAt)
		if err != nil {
			return nil, fmt.Errorf("queue public delivery: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("failed to commit transaction: %w", err)
	}

	if queued {
		federation.WakePublicDelivery()
	}
	return &newReply, nil
}

// GetByPostID retrieves all replies for a post, sorted by popularity then time
func (r *ReplyRepository) GetByPostID(ctx context.Context, postID, userDID string) ([]*models.Reply, error) {
	return r.GetByPostIDPage(ctx, postID, userDID, 20, 0)
}
func (r *ReplyRepository) GetByPostIDPage(ctx context.Context, postID, userDID string, limit, offset int) ([]*models.Reply, error) {
	limit, offset = boundedPage(limit, offset, 20)

	allowed, err := NewPostRepository().CanView(ctx, postID, userDID)
	if err != nil {
		return nil, err
	}
	if !allowed {
		return nil, fmt.Errorf("post not found")
	}
	return r.ThreadPage(ctx, postID, userDID, "", limit, offset)
}

// Match a Note to the canonical parent URI, never just a UUID suffix.
// Check both audiences. The same predicate drives pagination and counts.
func remoteThreadSQL() string {
	return ` FROM posts p JOIN posts n ON n.in_reply_to_uri =
 CASE WHEN p.is_remote THEN NULLIF(p.original_post_uri,'')
 ELSE NULLIF($3::text,'') || '/posts/' || p.id::text END
 WHERE p.id=$1 AND n.is_remote AND n.id<>p.id AND ` + postVisibilitySQL("p", "$2") + " AND " + postVisibilitySQL("n", "$2")
}

func RemoteReplyCount(ctx context.Context, postID, viewer, origin string) (int, error) {
	var n int
	err := db.GetDB().QueryRow(ctx, "SELECT count(*)"+remoteThreadSQL(), postID, viewer, strings.TrimRight(origin, "/")).Scan(&n)
	return n, err
}

func (r *ReplyRepository) ThreadPage(ctx context.Context, postID, userDID, origin string, limit, offset int) ([]*models.Reply, error) {
	limit, offset = boundedPage(limit, offset, 20)
	// A remote reply remains a Note so that edits, deletion and audience
	// changes apply immediately without copying private content into replies.
	query := `WITH thread AS (
 SELECT r.id,r.post_id,r.parent_id,r.author_did,r.content,r.depth,r.likes_count,
 r.direct_reply_count,r.total_reply_count,r.created_at,r.updated_at,false AS is_remote
 FROM replies r JOIN posts p ON p.id=r.post_id
 WHERE r.post_id=$1 AND r.deleted_at IS NULL AND ` + postVisibilitySQL("p", "$2") + `
 UNION ALL
 SELECT n.id,p.id,NULL::uuid,n.author_did,n.content,1,0,n.direct_reply_count,n.total_reply_count,
 n.created_at,n.updated_at,true ` + remoteThreadSQL() + `)
 SELECT r.*,COALESCE(u.username,NULLIF(regexp_replace(r.author_did,'^.*/',''),''),'unknown'),
 (NOT r.is_remote AND $2::text<>'' AND EXISTS(SELECT 1 FROM reply_interactions ri WHERE ri.reply_id=r.id AND ri.actor_did=$2))
 FROM thread r LEFT JOIN users u ON u.did=r.author_did
 ORDER BY r.likes_count DESC,r.created_at ASC,r.id ASC LIMIT $4 OFFSET $5`
	args := []any{postID, userDID, strings.TrimRight(origin, "/"), limit, offset}
	rows, err := db.GetDB().Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to get replies: %w", err)
	}
	defer rows.Close()

	replies := make([]*models.Reply, 0)
	for rows.Next() {
		var reply models.Reply
		err := rows.Scan(
			&reply.ID,
			&reply.PostID,
			&reply.ParentID,
			&reply.AuthorDID,
			&reply.Content,
			&reply.Depth,
			&reply.LikesCount,
			&reply.DirectReplyCount,
			&reply.TotalReplyCount,
			&reply.CreatedAt,
			&reply.UpdatedAt,
			&reply.IsRemote,
			&reply.Username,
			&reply.Liked,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to scan reply: %w", err)
		}
		replies = append(replies, &reply)
	}

	return replies, rows.Err()
}

// GetByID retrieves a single reply by ID
func (r *ReplyRepository) GetByID(ctx context.Context, id string) (*models.Reply, error) {
	query := `
		SELECT r.id, r.post_id, r.parent_id, r.author_did, r.content, r.depth,
		       r.likes_count, r.direct_reply_count, r.total_reply_count, r.created_at, r.updated_at
		FROM replies r
		WHERE r.id = $1 AND r.deleted_at IS NULL
	`
	var reply models.Reply
	err := db.GetDB().QueryRow(ctx, query, id).Scan(
		&reply.ID,
		&reply.PostID,
		&reply.ParentID,
		&reply.AuthorDID,
		&reply.Content,
		&reply.Depth,
		&reply.LikesCount,
		&reply.DirectReplyCount,
		&reply.TotalReplyCount,
		&reply.CreatedAt,
		&reply.UpdatedAt,
	)
	if err == pgx.ErrNoRows {
		return nil, fmt.Errorf("reply not found")
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get reply: %w", err)
	}
	return &reply, nil
}
