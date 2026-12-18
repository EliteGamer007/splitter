// Package peers exercises real signed HTTP requests between independent Splitter processes.
package peers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"splitter/internal/config"
	"splitter/internal/db"
	"splitter/internal/models"
	"splitter/internal/server"
	"splitter/tests/testdb"
)

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// Each child gets its own package globals, signing key and migrated database.
func TestPeerProcess(t *testing.T) {
	if os.Getenv("SPLITTER_PEER_CHILD") != "1" {
		t.Skip("started by TestSignedThread")
	}
	raw := os.Getenv("TEST_DATABASE_URL")
	_, err := testdb.ParseLocalURL(raw)
	check(t, err)
	ctx := context.Background()
	db.DB, err = pgxpool.New(ctx, raw)
	check(t, err)
	check(t, db.ApplyMigrations(ctx, db.DB, "../../migrations"))
	cfg := config.Load()
	if !strings.HasPrefix(cfg.Federation.URL, "http://127.0.0.1:") {
		t.Fatal("expected loopback")
	}
	app := server.NewServer(cfg).Echo()
	addr := strings.TrimPrefix(cfg.Federation.URL, "http://")
	if os.Getenv("SPLITTER_TEST_DRAIN") == "manual" {
		check(t, serveControlled(addr, app))
		return
	}
	startWebDelivery(ctx)
	check(t, app.Start(addr))
}

type peer struct {
	Name, URL string
	pool      *pgxpool.Pool
	dsn       string
	manual    bool
	stop      func()
}

func localURL(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	check(t, err)
	defer l.Close()
	return "http://" + l.Addr().String()
}

func eventually(t *testing.T, description string, ready func() bool) {
	t.Helper()
	for end := time.Now().Add(15 * time.Second); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
		if ready() {
			return
		}
	}
	t.Fatalf("timeout waiting for %s", description)
}

func (p *peer) start(t *testing.T, admin *pgxpool.Pool, other peer) {
	ctx := context.Background()
	name := fmt.Sprintf("splitter_repair_peer_%d", time.Now().UnixNano())
	_, err := admin.Exec(ctx, "CREATE DATABASE "+name)
	check(t, err)
	t.Cleanup(func() {
		if _, err := admin.Exec(ctx, "DROP DATABASE "+name+" WITH (FORCE)"); err != nil {
			t.Error(err)
		}
	})
	u, err := testdb.ParseLocalURL(os.Getenv("TEST_DATABASE_URL"))
	check(t, err)
	u.Path = "/" + name
	p.pool, err = pgxpool.New(ctx, u.String())
	check(t, err)
	t.Cleanup(p.pool.Close)
	p.dsn = u.String()
	p.launch(t, other)
}

// Restarting the child retains the same database, server URL and signing key.
func (p *peer) launch(t *testing.T, other peer) {
	mode := "web"
	if p.manual {
		mode = "manual"
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestPeerProcess$", "-test.v")
	cmd.Env = append(os.Environ(), "SPLITTER_PEER_CHILD=1", "TEST_DATABASE_URL="+p.dsn, "SPLITTER_TEST_DRAIN="+mode,
		"ENV_FILE=nonexistent-peer-test.env", "ENV=test", "FEDERATION_ENABLED=true", "FEDERATION_DOMAIN="+p.Name,
		"FEDERATION_URL="+p.URL, "BASE_URL="+p.URL, "FEDERATION_LOCAL_PEERS="+p.URL+","+other.URL,
		"FEDERATION_INSTANCE_MAP="+p.Name+"="+p.URL+","+other.Name+"="+other.URL,
		"JWT_SECRET=disposable-test-only-signing-secret-"+p.Name, "SPLIT_BOT_API_KEY=", "GEMINI_API_KEY=")
	var logs bytes.Buffer
	cmd.Stdout = &logs
	cmd.Stderr = &logs
	check(t, cmd.Start())
	p.stop = func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}
	stop := p.stop
	t.Cleanup(func() {
		stop()
		if t.Failed() {
			t.Log(logs.String())
		}
	})
	eventually(t, p.Name+" startup", func() bool {
		resp, err := http.Get(p.URL + "/api/v1/health")
		if err != nil {
			return false
		}
		resp.Body.Close()
		return resp.StatusCode == 200
	})
}

type session struct {
	Token string
	User  json.RawMessage
}

func (p peer) api(t *testing.T, token, path string, body any, want int, result any) {
	t.Helper()
	method, mime, data := "GET", "application/json", ""
	if body != nil {
		method = "POST"
		if form, ok := body.(url.Values); ok {
			var buf bytes.Buffer
			writer := multipart.NewWriter(&buf)
			for k, v := range form {
				check(t, writer.WriteField(k, v[0]))
			}
			check(t, writer.Close())
			data, mime = buf.String(), writer.FormDataContentType()
		} else {
			b, err := json.Marshal(body)
			check(t, err)
			data = string(b)
		}
	}
	req, err := http.NewRequest(method, p.URL+"/api/v1"+path, strings.NewReader(data))
	check(t, err)
	req.Header.Set("Content-Type", mime)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	check(t, err)
	defer resp.Body.Close()
	if resp.StatusCode != want {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("%s %s: %d %s", p.Name, path, resp.StatusCode, b)
	}
	if result != nil {
		check(t, json.NewDecoder(resp.Body).Decode(result))
	}
}
func (p peer) register(t *testing.T, name string) session {
	var s session
	p.api(t, "", "/auth/register", map[string]string{"username": name, "email": name + "@example.invalid", "password": "Test-Only-123!", "instance_domain": p.Name}, 201, &s)
	if s.Token == "" {
		t.Fatal("missing session")
	}
	return s
}

func TestSignedThread(t *testing.T) {
	raw := os.Getenv("TEST_DATABASE_URL")
	if raw == "" {
		t.Skip("requires a local disposable TEST_DATABASE_URL with CREATEDB")
	}
	_, err := testdb.ParseLocalURL(raw)
	check(t, err)
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, raw)
	check(t, err)
	t.Cleanup(admin.Close)
	a, b := peer{Name: "alpha.test", URL: localURL(t)}, peer{Name: "bravo.test", URL: localURL(t)}
	a.start(t, admin, b)
	b.start(t, admin, a)
	alice, bob, eve := a.register(t, "alice"), b.register(t, "bobby"), a.register(t, "eve")
	b.api(t, bob.Token, "/federation/follow", map[string]string{"handle": "alice@alpha.test"}, 200, nil)
	eventually(t, "signed Follow and Accept", func() bool {
		var n int
		return b.pool.QueryRow(ctx, "SELECT count(*) FROM follows WHERE following_did=$1 AND status='accepted'", a.URL+"/ap/users/alice").Scan(&n) == nil && n == 1
	})
	t.Log("Bob followed Alice across servers")
	var root models.Post
	a.api(t, alice.Token, "/posts", url.Values{"content": {"Sunrise ride on Saturday?"}, "visibility": {"public"}}, 201, &root)
	var remoteID string
	eventually(t, "remote post", func() bool {
		return b.pool.QueryRow(ctx, "SELECT id FROM posts WHERE original_post_uri=$1", a.URL+"/posts/"+root.ID).Scan(&remoteID) == nil
	})
	var reply models.Reply
	b.api(t, bob.Token, "/posts/"+remoteID+"/replies", map[string]string{"content": "Count me in. Meet at the bridge?"}, 201, &reply)
	// The public shared inbox and direct delivery to Alice exercise duplicate delivery.
	eventually(t, "both signed deliveries", func() bool {
		var n int
		return b.pool.QueryRow(ctx, "SELECT count(*) FROM outbox_activities WHERE activity_type='Create' AND status='sent'").Scan(&n) == nil && n >= 2
	})
	for _, side := range []struct {
		p  peer
		s  session
		id string
	}{{a, alice, root.ID}, {b, bob, remoteID}} {
		path := "/posts/" + side.id
		var post models.Post
		var replies []models.Reply
		side.p.api(t, side.s.Token, path, nil, 200, &post)
		side.p.api(t, side.s.Token, path+"/replies", nil, 200, &replies)
		if len(replies) != 1 || replies[0].Username != "bobby" || replies[0].Content != reply.Content || replies[0].PostID != side.id || post.TotalReplyCount != 1 || post.DirectReplyCount != 1 {
			t.Fatalf("%s: count %d/%d, replies %+v", side.p.Name, post.DirectReplyCount, post.TotalReplyCount, replies)
		}
	}
	t.Log("One reply on each server after two signed deliveries")
	var private models.Post
	a.api(t, alice.Token, "/posts", url.Values{"content": {"Just our group"}, "visibility": {"followers"}}, 201, &private)
	a.api(t, eve.Token, "/posts/"+private.ID+"/replies", nil, 404, nil)
	a.api(t, eve.Token, "/posts/"+private.ID+"/replies", map[string]string{"content": "No access"}, 404, nil)
	var restrictedID string
	eventually(t, "follower-only post delivered to Bob", func() bool {
		return b.pool.QueryRow(ctx, "SELECT id FROM posts WHERE original_post_uri=$1", a.URL+"/posts/"+private.ID).Scan(&restrictedID) == nil
	})
	b.api(t, bob.Token, "/posts/"+restrictedID+"/replies", map[string]string{"content": "Private route"}, 201, nil)
	eventually(t, "private reply visible to Alice", func() bool {
		var list []models.Reply
		a.api(t, alice.Token, "/posts/"+private.ID+"/replies", nil, 200, &list)
		return len(list) == 1 && list[0].Content == "Private route" && list[0].IsRemote
	})
	a.api(t, eve.Token, "/posts/"+private.ID+"/replies", nil, 404, nil)
	a.api(t, "", "/posts/"+private.ID+"/replies", nil, 404, nil)
	t.Log("Alice sees Bob's restricted reply. Eve and anonymous visitors cannot read the thread.")
	if script := os.Getenv("PEER_BROWSER_SCRIPT"); script != "" {
		payload, err := json.Marshal([]any{[]any{a.URL, alice, root.ID}, []any{b.URL, bob, remoteID}})
		check(t, err)
		cmd := exec.Command("node", script)
		cmd.Stdin = bytes.NewReader(payload)
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		check(t, cmd.Run())
	}
	// Local and remote replies share one ordered page boundary.
	a.api(t, alice.Token, "/posts/"+root.ID+"/replies", map[string]string{"content": "See you there."}, 201, nil)
	seen := map[string]bool{}
	for offset := 0; offset < 2; offset++ {
		var page []models.Reply
		a.api(t, alice.Token, fmt.Sprintf("/posts/%s/replies?limit=1&offset=%d", root.ID, offset), nil, 200, &page)
		if len(page) != 1 || seen[page[0].ID] {
			t.Fatalf("invalid mixed page %d: %+v", offset, page)
		}
		seen[page[0].ID] = true
	}
}
