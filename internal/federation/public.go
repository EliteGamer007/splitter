package federation

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"splitter/internal/db"
)

// QueuePublicNote runs on the caller's transaction. Only local lookups belong
// here: an unavailable peer must never be a prerequisite for posting.
func QueuePublicNote(ctx context.Context, tx pgx.Tx, origin, author, postID, replyID, content, media string, created time.Time) (bool, error) {
	var username, visibility, owner, parentURI string
	var remote bool
	err := tx.QueryRow(ctx, `SELECT u.username,p.visibility,p.author_did,p.is_remote,COALESCE(p.original_post_uri,'')
 FROM posts p JOIN users u ON u.did=$2 WHERE p.id=$1`, postID, author).Scan(&username, &visibility, &owner, &remote, &parentURI)
	if err != nil || visibility != "public" {
		return false, err
	}
	origin = strings.TrimRight(origin, "/")
	actor := origin + "/ap/users/" + username
	id, parent, direct := postID, "", ""
	if replyID != "" {
		id = replyID
		parent = origin + "/posts/" + postID
		if remote {
			if parentURI == "" {
				return false, fmt.Errorf("remote parent has no canonical URI")
			}
			parent, direct = parentURI, owner
		}
	}
	if strings.HasPrefix(media, "/") {
		media = origin + media
	}
	activity := BuildCreateNoteActivity(actor, id, content, created, media, parent)
	body, err := json.Marshal(activity)
	if err != nil {
		return false, err
	}

	// Prioritize the original author, then explicitly configured peers, then
	// followers. A shared inbox can also be returned as an actor's own inbox.
	var targets []string
	seen := map[string]bool{}
	add := func(inbox string) {
		if inbox != "" && !seen[inbox] {
			seen[inbox] = true
			targets = append(targets, inbox)
		}
	}
	if direct != "" {
		var inbox string
		err = tx.QueryRow(ctx, `SELECT inbox_url FROM remote_actors WHERE actor_uri=$1`, direct).Scan(&inbox)
		if err != nil && err != pgx.ErrNoRows {
			return false, err
		}
		if err == nil {
			add(inbox)
		}
	}
	var shared []string
	for domain, base := range InstanceURLMap {
		if domain != GetInstanceDomain() && base != "" && strings.TrimRight(base, "/") != origin {
			shared = append(shared, strings.TrimRight(base, "/")+"/ap/shared-inbox")
		}
	}
	sort.Strings(shared)
	for _, inbox := range shared {
		add(inbox)
	}
	rows, err := tx.Query(ctx, `SELECT DISTINCT ra.inbox_url FROM follows f JOIN remote_actors ra
 ON ra.actor_uri=f.follower_did OR 'did:key:'||ra.username||'@'||ra.domain=f.follower_did
 WHERE f.following_did=$1 AND f.status='accepted' AND ra.inbox_url IS NOT NULL
 ORDER BY ra.inbox_url`, author)
	if err != nil {
		return false, err
	}
	inboxes, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return false, err
	}
	for _, inbox := range inboxes {
		add(inbox)
	}
	if len(targets) == 0 {
		return false, nil
	}
	if err = db.CheckGrowthBudget(ctx, tx, int64(len(targets)*(len(body)+512))); err != nil {
		return false, err
	}
	// Bound each INSERT without silently dropping followers beyond the first page.
	for start := 0; start < len(targets); start += 50 {
		page := targets[start:min(start+50, len(targets))]
		_, err = tx.Exec(ctx, `INSERT INTO outbox_activities
 (activity_type,payload,target_inbox,status,next_retry_at,source_post_id,source_reply_id)
 SELECT 'Create',$1::jsonb,inbox,'pending',now(),$3::uuid,NULLIF($4,'')::uuid FROM unnest($2::text[]) AS inbox`,
			string(body), page, postID, replyID)
		if err != nil {
			return false, err
		}
	}
	return true, nil
}
