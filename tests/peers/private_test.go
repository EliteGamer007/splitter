package peers

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/jackc/pgx/v5/pgxpool"
	"os"
	"os/exec"
	"splitter/tests/testdb"
	"testing"
)

func TestPrivatePeers(t *testing.T) {
	raw := os.Getenv("TEST_DATABASE_URL")
	if raw == "" {
		t.Skip("requires local disposable PostgreSQL")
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
	alice, bob := a.register(t, "alice"), b.register(t, "bobby")
	var mod session
	t.Run("moderation", func(t *testing.T) {
		a.register(t, "reviewer")
		_, err := a.pool.Exec(ctx, "UPDATE users SET role='moderator' WHERE username='reviewer'")
		check(t, err)

		a.api(t, "", "/auth/login", map[string]string{"username": "reviewer", "password": "Test-Only-123!"}, 200, &mod)
		for _, path := range []string{"/admin/moderation-queue", "/admin/ai-actions", "/admin/appeals", "/admin/federation-inspector"} {
			a.api(t, alice.Token, path, nil, 403, nil)
			a.api(t, mod.Token, path, nil, 200, nil)
		}
	})
	if script := os.Getenv("PEER_DM_BROWSER"); script != "" && !t.Failed() {
		payload, err := json.Marshal([]string{a.URL, b.URL, mod.Token})
		check(t, err)
		cmd := exec.Command("node", script)
		cmd.Stdin = bytes.NewReader(payload)
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		check(t, cmd.Run())
	}
	b.api(t, bob.Token, "/federation/follow", map[string]string{"handle": "alice@alpha.test"}, 200, nil)
	for _, s := range []struct {
		from, to          peer
		token, name, body string
	}{{b, a, bob.Token, "alice", "opaque-ping"}, {a, b, alice.Token, "bobby", "opaque-reply"}} {
		var target string
		eventually(t, "peer identity", func() bool {
			return s.from.pool.QueryRow(ctx, "SELECT id FROM users WHERE did=$1", s.to.URL+"/ap/users/"+s.name).Scan(&target) == nil
		})
		var result struct {
			Error string `json:"federation_error"`
		}
		s.from.api(t, s.token, "/messages/send", map[string]string{"recipient_id": target, "ciphertext": s.body}, 201, &result)
		if result.Error != "" {
			t.Fatal(result.Error)
		}
		eventually(t, "private delivery to "+s.name, func() bool {
			var n int
			return s.to.pool.QueryRow(ctx, "SELECT count(*) FROM messages m JOIN users u ON u.id=m.recipient_id WHERE u.username=$1 AND m.ciphertext=$2 AND coalesce(m.content,'')=''", s.name, s.body).Scan(&n) == nil && n == 1
		})
		var leaked int
		check(t, s.to.pool.QueryRow(ctx, "SELECT count(*) FROM posts WHERE content LIKE '%' || $1::text || '%'", s.body).Scan(&leaked))
		if leaked != 0 {
			t.Fatal("private message appeared as post")
		}
	}
}
