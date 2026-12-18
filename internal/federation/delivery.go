package federation

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"

	"splitter/internal/db"
)

// Activity represents an ActivityPub activity
type Activity struct {
	Context interface{} `json:"@context"`
	ID      string      `json:"id"`
	Type    string      `json:"type"`
	Actor   string      `json:"actor"`
	Object  interface{} `json:"object"`
	To      []string    `json:"to,omitempty"`
	CC      []string    `json:"cc,omitempty"`
}

// Note represents an ActivityPub Note (post)
type Note struct {
	Context       interface{}       `json:"@context,omitempty"`
	ID            string            `json:"id"`
	Type          string            `json:"type"`
	Visibility    string            `json:"splitter_visibility,omitempty"`
	AttributedTo  string            `json:"attributedTo"`
	Content       string            `json:"content"`
	Ciphertext    string            `json:"ciphertext,omitempty"`
	EncryptedKeys map[string]string `json:"encrypted_keys,omitempty"`
	InReplyTo     string            `json:"inReplyTo,omitempty"`
	Attachment    []Attachment      `json:"attachment,omitempty"`
	Published     string            `json:"published"`
	To            []string          `json:"to,omitempty"`
	CC            []string          `json:"cc,omitempty"`
}

// Attachment represents an ActivityPub media attachment
type Attachment struct {
	Type      string `json:"type"`
	MediaType string `json:"mediaType"`
	URL       string `json:"url"`
}

// DeliverActivity sends an activity to a remote inbox with HTTP Signature
func DeliverActivity(activity *Activity, targetInbox string) error {
	ctx := context.Background()

	// Serialize activity
	body, err := json.Marshal(activity)
	if err != nil {
		return fmt.Errorf("failed to marshal activity: %w", err)
	}

	// Store in outbox
	// Reserve the first attempt before leaving PostgreSQL so a separate
	// worker cannot race this synchronous send.
	var row delivery
	row.body, row.inbox = body, targetInbox
	err = db.GetDB().QueryRow(ctx, `INSERT INTO outbox_activities
 (activity_type,payload,target_inbox,status,next_retry_at,last_attempt_at)
 VALUES ($1,$2::jsonb,$3,'pending',now()+interval '30 seconds',now())
 RETURNING id::text,next_retry_at`, activity.Type, string(body), targetInbox).Scan(&row.id, &row.lease)
	if err != nil {
		return fmt.Errorf("store outbound activity: %w", err)
	}
	return row.send(ctx)
}

// DeliverToActor resolves a remote actor and delivers an activity to their inbox
func DeliverToActor(activity *Activity, actorURI string) error {
	if actorURI == "" {
		return fmt.Errorf("actor URI is required")
	}

	actor, err := resolveActorFromURI(actorURI)
	if err != nil {
		return fmt.Errorf("failed to resolve actor %s: %w", actorURI, err)
	}

	if actor == nil || actor.InboxURL == "" {
		return fmt.Errorf("actor inbox not found for %s", actorURI)
	}

	return DeliverActivity(activity, actor.InboxURL)
}

// DeliverToFollowers delivers an activity to all remote followers of a user
// For public posts, also delivers to all known instance shared inboxes
func DeliverToFollowers(activity *Activity, authorDID string) {
	visibility := "followers"
	for _, to := range activity.To {
		if to == publicAudience {
			visibility = "public"
		}
	}
	DeliverPostToAudience(activity, authorDID, visibility)
}

// deliverToAllKnownInboxes delivers to all unique remote inboxes
// Simpler approach for local testing with 2 instances
func deliverToAllKnownInboxes(activity *Activity, authorDID string) {
	ctx := context.Background()
	domain := GetInstanceDomain()
	log.Printf("[Federation] deliverToAllKnownInboxes: domain=%s, authorDID=%s", domain, authorDID)

	// Get all remote actors from OTHER instances
	rows, err := db.GetDB().Query(ctx,
		`SELECT DISTINCT inbox_url FROM remote_actors WHERE domain != $1 AND domain != ''`, domain)
	if err != nil {
		log.Printf("[Federation] Failed to get remote inboxes: %v", err)
		return
	}
	defer rows.Close()

	var inboxes []string
	for rows.Next() {
		var inbox string
		if err := rows.Scan(&inbox); err == nil {
			inboxes = append(inboxes, inbox)
		}
	}

	// Also try delivering to the other instance's shared inbox
	for otherDomain, otherURL := range InstanceURLMap {
		if otherDomain != domain {
			sharedInbox := otherURL + "/ap/shared-inbox"
			log.Printf("[Federation] Adding shared inbox for %s: %s", otherDomain, sharedInbox)
			inboxes = append(inboxes, sharedInbox)
		}
	}

	// Deduplicate
	log.Printf("[Federation] Total inboxes to deliver to: %d", len(inboxes))
	seen := make(map[string]bool)
	for _, inbox := range inboxes {
		if seen[inbox] {
			continue
		}
		seen[inbox] = true
		go func(inboxURL string) {
			if err := DeliverActivity(activity, inboxURL); err != nil {
				log.Printf("[Federation] Failed to deliver to %s: %v", inboxURL, err)
			}
		}(inbox)
	}
}

// SendFollow sends a Follow activity to a remote actor
func SendFollow(localActorURI string, remoteActor *RemoteActor) error {
	activity := &Activity{
		Context: "https://www.w3.org/ns/activitystreams",
		ID:      fmt.Sprintf("%s/activities/follow-%d", localActorURI, time.Now().UnixNano()),
		Type:    "Follow",
		Actor:   localActorURI,
		Object:  remoteActor.ActorURI,
	}

	return DeliverActivity(activity, remoteActor.InboxURL)
}

// BuildCreateNoteActivity creates a Create activity wrapping a Note.
// mediaURL is the absolute URL to attached media (empty if none).
// inReplyTo is the URI of the parent post/note (empty if not a reply).
func BuildCreateNoteActivity(actorURI, postID, content string, createdAt time.Time, mediaURL, inReplyTo string) *Activity {
	domain := GetInstanceDomain()
	baseURL := resolveInstanceURL(domain)

	note := Note{
		ID:           fmt.Sprintf("%s/posts/%s", baseURL, postID),
		Type:         "Note",
		AttributedTo: actorURI,
		Content:      content,
		InReplyTo:    inReplyTo,
		Published:    createdAt.UTC().Format(time.RFC3339),
		To:           []string{"https://www.w3.org/ns/activitystreams#Public"},
	}

	if mediaURL != "" {
		note.Attachment = []Attachment{{
			Type:      "Document",
			MediaType: "image/jpeg",
			URL:       mediaURL,
		}}
	}

	return &Activity{
		Context: "https://www.w3.org/ns/activitystreams",
		ID:      fmt.Sprintf("%s/activities/create-%s", baseURL, postID),
		Type:    "Create",
		Actor:   actorURI,
		Object:  note,
		To:      []string{"https://www.w3.org/ns/activitystreams#Public"},
	}
}

func BuildLikeActivity(actorURI, objectURI string) *Activity {
	domain := GetInstanceDomain()
	baseURL := resolveInstanceURL(domain)
	activityID := fmt.Sprintf("%s/activities/like-%d", baseURL, time.Now().UnixNano())

	return &Activity{
		Context: "https://www.w3.org/ns/activitystreams",
		ID:      activityID,
		Type:    "Like",
		Actor:   actorURI,
		Object:  objectURI,
	}
}

func BuildAnnounceActivity(actorURI, objectURI string) *Activity {
	domain := GetInstanceDomain()
	baseURL := resolveInstanceURL(domain)
	activityID := fmt.Sprintf("%s/activities/announce-%d", baseURL, time.Now().UnixNano())

	return &Activity{
		Context: "https://www.w3.org/ns/activitystreams",
		ID:      activityID,
		Type:    "Announce",
		Actor:   actorURI,
		Object:  objectURI,
		To:      []string{"https://www.w3.org/ns/activitystreams#Public"},
	}
}

func BuildDeleteActivity(actorURI, objectURI string) *Activity {
	domain := GetInstanceDomain()
	baseURL := resolveInstanceURL(domain)
	activityID := fmt.Sprintf("%s/activities/delete-%d", baseURL, time.Now().UnixNano())

	return &Activity{
		Context: "https://www.w3.org/ns/activitystreams",
		ID:      activityID,
		Type:    "Delete",
		Actor:   actorURI,
		Object:  objectURI,
		To:      []string{"https://www.w3.org/ns/activitystreams#Public"},
	}
}

func BuildUpdateActorActivity(actorURI, username, displayName, summary, avatarURL, publicKeyPEM, encryptionPublicKey string) *Activity {
	domain := GetInstanceDomain()
	baseURL := resolveInstanceURL(domain)
	activityID := fmt.Sprintf("%s/activities/update-%d", baseURL, time.Now().UnixNano())

	object := map[string]interface{}{
		"id":                actorURI,
		"type":              "Person",
		"preferredUsername": username,
		"name":              displayName,
		"summary":           summary,
		"inbox":             fmt.Sprintf("%s/ap/users/%s/inbox", baseURL, username),
		"outbox":            fmt.Sprintf("%s/ap/users/%s/outbox", baseURL, username),
		"publicKey": map[string]interface{}{
			"id":           actorURI + "#main-key",
			"owner":        actorURI,
			"publicKeyPem": publicKeyPEM,
		},
	}

	if strings.TrimSpace(encryptionPublicKey) != "" {
		object["encryption_public_key"] = encryptionPublicKey
	}

	if trimmedAvatar := strings.TrimSpace(avatarURL); trimmedAvatar != "" {
		resolvedAvatar := trimmedAvatar
		if strings.HasPrefix(resolvedAvatar, "/") {
			resolvedAvatar = strings.TrimRight(baseURL, "/") + resolvedAvatar
		}
		object["icon"] = map[string]interface{}{
			"type":      "Image",
			"mediaType": "image/jpeg",
			"url":       resolvedAvatar,
		}
	}

	return &Activity{
		Context: "https://www.w3.org/ns/activitystreams",
		ID:      activityID,
		Type:    "Update",
		Actor:   actorURI,
		Object:  object,
		To:      []string{"https://www.w3.org/ns/activitystreams#Public"},
	}
}

// IsDomainBlocked checks if a domain is blocked for federation
func IsDomainBlocked(ctx context.Context, domain string) bool {
	var exists bool
	err := db.GetDB().QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM blocked_domains WHERE domain = $1)`, domain,
	).Scan(&exists)
	if err != nil {
		return false
	}
	return exists
}

// IsActivityProcessed checks if an activity has already been processed (deduplication)
func IsActivityProcessed(ctx context.Context, activityID string) bool {
	var exists bool
	err := db.GetDB().QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM activity_deduplication WHERE activity_id = $1)`, activityID,
	).Scan(&exists)
	if err != nil {
		return false
	}
	return exists
}

// MarkActivityProcessed records an activity as processed
func MarkActivityProcessed(ctx context.Context, activityID string) error {
	_, err := db.GetDB().Exec(ctx,
		`INSERT INTO activity_deduplication (activity_id, expires_at)
		 VALUES ($1, now() + interval '7 days')
		 ON CONFLICT DO NOTHING`, activityID)
	return err
}
