package services

import (
	"context"
	"errors"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"

	"github.com/BitaceS/talepanel/api/internal/models"
)

type sftpEnv struct {
	pool *pgxpool.Pool
	svc  *SFTPService
	mr   *miniredis.Miniredis
}

func newSFTPEnv(t *testing.T) *sftpEnv {
	t.Helper()
	pool := openTestDB(t)
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	return &sftpEnv{pool: pool, mr: mr, svc: NewSFTPService(pool, rdb, NewPermissionService(pool), nil, nil)}
}

func (e *sftpEnv) username(t *testing.T, id uuid.UUID) string {
	t.Helper()
	var name string
	if err := e.pool.QueryRow(context.Background(), `SELECT username FROM users WHERE id = $1`, id).Scan(&name); err != nil {
		t.Fatal(err)
	}
	return name
}

func (e *sftpEnv) nodeOf(t *testing.T, serverID uuid.UUID) uuid.UUID {
	t.Helper()
	var id uuid.UUID
	if err := e.pool.QueryRow(context.Background(), `SELECT node_id FROM servers WHERE id = $1`, serverID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestSFTPAuthenticateWithKey(t *testing.T) {
	e := newSFTPEnv(t)
	ctx := context.Background()
	owner := seedTestUser(t, e.pool, models.RoleUser)
	stranger := seedTestUser(t, e.pool, models.RoleUser)
	srv := seedServerWithLimits(t, e.pool, owner)
	node := e.nodeOf(t, srv)

	pub, _ := newEd25519Key(t)
	key, err := e.svc.AddKey(ctx, owner, "laptop", pub+" me@laptop")
	if err != nil {
		t.Fatalf("AddKey: %v", err)
	}
	if _, err := e.svc.AddKey(ctx, owner, "again", pub); !errors.Is(err, ErrSSHKeyExists) {
		t.Fatalf("duplicate key: %v", err)
	}
	strangerPub, _ := newEd25519Key(t)
	if _, err := e.svc.AddKey(ctx, stranger, "mine", strangerPub); err != nil {
		t.Fatal(err)
	}

	login := SFTPUsername(e.username(t, owner), srv)
	grant, err := e.svc.Authenticate(ctx, node, SFTPAuthRequest{Username: login, Method: "publickey", PublicKey: pub})
	if err != nil {
		t.Fatalf("owner with key: %v", err)
	}
	if grant.ServerID != srv || grant.UserID != owner || grant.Credential != "key:"+key.ID.String() {
		t.Fatalf("grant = %+v", grant)
	}

	denied := []struct {
		name string
		node uuid.UUID
		req  SFTPAuthRequest
	}{
		{"other node", uuid.New(), SFTPAuthRequest{Username: login, Method: "publickey", PublicKey: pub}},
		{"someone else's key", node, SFTPAuthRequest{Username: login, Method: "publickey", PublicKey: strangerPub}},
		{"stranger on the server", node, SFTPAuthRequest{Username: SFTPUsername(e.username(t, stranger), srv), Method: "publickey", PublicKey: strangerPub}},
		{"unknown server", node, SFTPAuthRequest{Username: e.username(t, owner) + ".ffffffff", Method: "publickey", PublicKey: pub}},
		{"bad username", node, SFTPAuthRequest{Username: e.username(t, owner), Method: "publickey", PublicKey: pub}},
		{"account password", node, SFTPAuthRequest{Username: login, Method: "password", Password: "Test-Password-1234!"}},
		{"other method", node, SFTPAuthRequest{Username: login, Method: "keyboard-interactive"}},
	}
	for _, d := range denied {
		if _, err := e.svc.Authenticate(ctx, d.node, d.req); !errors.Is(err, ErrSFTPDenied) {
			t.Errorf("%s: got %v, want denied", d.name, err)
		}
	}

	check := SFTPSessionCheck{UserID: owner, ServerID: srv, Credential: grant.Credential}
	if ok, err := e.svc.CheckSession(ctx, node, check); err != nil || !ok {
		t.Fatalf("session check: %v %v", ok, err)
	}
	if ok, _ := e.svc.CheckSession(ctx, uuid.New(), check); ok {
		t.Fatal("session allowed on another node")
	}

	// Deactivated: login and open sessions refused.
	if _, err := e.pool.Exec(ctx, `UPDATE users SET is_active = false WHERE id = $1`, owner); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Authenticate(ctx, node, SFTPAuthRequest{Username: login, Method: "publickey", PublicKey: pub}); !errors.Is(err, ErrSFTPDenied) {
		t.Fatalf("inactive user: %v", err)
	}
	if ok, _ := e.svc.CheckSession(ctx, node, check); ok {
		t.Fatal("inactive user's session allowed")
	}
	_, _ = e.pool.Exec(ctx, `UPDATE users SET is_active = true WHERE id = $1`, owner)

	// Removing the key ends the session.
	if err := e.svc.DeleteKey(ctx, stranger, key.ID); !errors.Is(err, ErrSSHKeyNotFound) {
		t.Fatalf("stranger deleted the owner's key: %v", err)
	}
	if err := e.svc.DeleteKey(ctx, owner, key.ID); err != nil {
		t.Fatal(err)
	}
	if ok, _ := e.svc.CheckSession(ctx, node, check); ok {
		t.Fatal("session allowed after its key was removed")
	}

	var logins int
	_ = e.pool.QueryRow(ctx, `SELECT COUNT(*) FROM activity_logs WHERE user_id = $1 AND action = 'server.sftp.login' AND server_id = $2`, owner, srv).Scan(&logins)
	if logins != 1 {
		t.Fatalf("audited logins = %d", logins)
	}
}

func TestSFTPAuthenticateWithPasswordAndMembers(t *testing.T) {
	e := newSFTPEnv(t)
	ctx := context.Background()
	owner := seedTestUser(t, e.pool, models.RoleUser)
	member := seedTestUser(t, e.pool, models.RoleUser)
	srv := seedServerWithLimits(t, e.pool, owner)
	node := e.nodeOf(t, srv)
	if _, err := e.pool.Exec(ctx,
		`INSERT INTO server_members (server_id, user_id, role, permissions) VALUES ($1, $2, 'admin', '{}')`,
		srv, member); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = e.pool.Exec(ctx, `DELETE FROM server_members WHERE server_id = $1`, srv) })

	pw, err := e.svc.NewPassword(ctx, member)
	if err != nil {
		t.Fatal(err)
	}
	login := SFTPUsername(e.username(t, member), srv)
	grant, err := e.svc.Authenticate(ctx, node, SFTPAuthRequest{Username: login, Method: "password", Password: pw})
	if err != nil {
		t.Fatalf("member with password: %v", err)
	}

	// Without server.files on this server: refused.
	if _, err := e.pool.Exec(ctx,
		`UPDATE server_members SET permissions = '{"server.files": false}' WHERE server_id = $1 AND user_id = $2`, srv, member); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Authenticate(ctx, node, SFTPAuthRequest{Username: login, Method: "password", Password: pw}); !errors.Is(err, ErrSFTPDenied) {
		t.Fatalf("member without server.files: %v", err)
	}
	check := SFTPSessionCheck{UserID: member, ServerID: srv, Credential: grant.Credential}
	if ok, _ := e.svc.CheckSession(ctx, node, check); ok {
		t.Fatal("session allowed without server.files")
	}
	_, _ = e.pool.Exec(ctx, `UPDATE server_members SET permissions = '{}' WHERE server_id = $1`, srv)
	if ok, _ := e.svc.CheckSession(ctx, node, check); !ok {
		t.Fatal("session refused with the permission back")
	}

	// A new password replaces the old one and ends its sessions.
	pw2, err := e.svc.NewPassword(ctx, member)
	if err != nil {
		t.Fatal(err)
	}
	if ok, _ := e.svc.CheckSession(ctx, node, check); ok {
		t.Fatal("session allowed after the password changed")
	}
	if _, err := e.svc.Authenticate(ctx, node, SFTPAuthRequest{Username: login, Method: "password", Password: pw}); !errors.Is(err, ErrSFTPDenied) {
		t.Fatalf("old password: %v", err)
	}

	// Too many failures lock the account on this node for a while, even
	// with the right password afterwards.
	for i := 0; i < sftpMaxFailures; i++ {
		_, _ = e.svc.Authenticate(ctx, node, SFTPAuthRequest{Username: login, Method: "password", Password: "wrong"})
	}
	if _, err := e.svc.Authenticate(ctx, node, SFTPAuthRequest{Username: login, Method: "password", Password: pw2}); !errors.Is(err, ErrSFTPDenied) {
		t.Fatalf("after %d failures: %v", sftpMaxFailures, err)
	}
	e.mr.FastForward(sftpFailureWindow)
	if _, err := e.svc.Authenticate(ctx, node, SFTPAuthRequest{Username: login, Method: "password", Password: pw2}); err != nil {
		t.Fatalf("after the window: %v", err)
	}

	if err := e.svc.ClearPassword(ctx, member); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Authenticate(ctx, node, SFTPAuthRequest{Username: login, Method: "password", Password: pw2}); !errors.Is(err, ErrSFTPDenied) {
		t.Fatalf("cleared password: %v", err)
	}
}

func TestSFTPConnectionInfoFromHeartbeat(t *testing.T) {
	e := newSFTPEnv(t)
	ctx := context.Background()
	owner := seedTestUser(t, e.pool, models.RoleUser)
	srv := seedServerWithLimits(t, e.pool, owner)
	node := e.nodeOf(t, srv)
	user := &models.User{ID: owner, Username: e.username(t, owner), Role: models.RoleUser}

	info, err := e.svc.ConnectionInfo(ctx, user, srv)
	if err != nil {
		t.Fatal(err)
	}
	if info.Available || info.Host != "daemon" || info.Username != SFTPUsername(user.Username, srv) {
		t.Fatalf("before heartbeat: %+v", info)
	}

	nodes := NewNodeService(e.pool)
	if _, err := nodes.UpdateNodeHeartbeat(ctx, node, NodeHeartbeatRequest{
		Isolation: &NodeIsolation{UID: true},
		SFTP:      &NodeSFTP{Enabled: true, Port: 2022, HostKeyFingerprint: "SHA256:abc"},
	}); err != nil {
		t.Fatal(err)
	}
	info, _ = e.svc.ConnectionInfo(ctx, user, srv)
	if !info.Available || info.Port != 2022 || info.HostKeyFingerprint != "SHA256:abc" || info.HasKeys || info.HasPassword {
		t.Fatalf("after heartbeat: %+v", info)
	}
	var iso bool
	_ = e.pool.QueryRow(ctx, `SELECT (metadata->'isolation'->>'uid')::bool FROM nodes WHERE id = $1`, node).Scan(&iso)
	if !iso {
		t.Fatal("isolation not stored next to sftp")
	}

	// A bogus fingerprint is dropped; a disabled server is not shown.
	_, _ = nodes.UpdateNodeHeartbeat(ctx, node, NodeHeartbeatRequest{SFTP: &NodeSFTP{Enabled: true, Port: 2022, HostKeyFingerprint: "<script>"}})
	info, _ = e.svc.ConnectionInfo(ctx, user, srv)
	if !info.Available || info.HostKeyFingerprint != "" {
		t.Fatalf("bogus fingerprint: %+v", info)
	}
	_, _ = nodes.UpdateNodeHeartbeat(ctx, node, NodeHeartbeatRequest{SFTP: &NodeSFTP{Enabled: false}})
	info, _ = e.svc.ConnectionInfo(ctx, user, srv)
	if info.Available {
		t.Fatalf("disabled: %+v", info)
	}
}
