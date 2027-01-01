package services

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"go.uber.org/zap"
	"golang.org/x/crypto/bcrypt"
	"golang.org/x/crypto/ssh"

	"github.com/BitaceS/talepanel/api/internal/models"
)

// SFTP access per server.
//
// The node runs the SSH/SFTP server (TaleDaemon v0.20+) but decides nothing
// itself: every login is sent here. A user signs in as
// "<panel username>.<first 8 characters of the server ID>" with one of their
// SSH public keys or their SFTP password, and needs server.files on that
// server. The account password is never accepted, so SFTP cannot be used to
// get around 2FA. While a session is open the node asks again every minute
// (CheckSession), so a removed key, a new password, a lost permission or a
// deactivated account ends it.

var (
	ErrSFTPDenied        = errors.New("sftp login refused")
	ErrSSHKeyInvalid     = errors.New("not a valid SSH public key")
	ErrSSHKeyType        = errors.New("unsupported key type")
	ErrSSHKeyExists      = errors.New("this key is already added")
	ErrSSHKeyLimit       = errors.New("too many SSH keys")
	ErrSSHKeyName        = errors.New("invalid key name")
	ErrSSHKeyNotFound    = errors.New("SSH key not found")
	ErrSFTPServerMissing = errors.New("server not found")
)

const (
	// PermServerFiles is the per-server permission SFTP requires, the same
	// one the web file manager uses.
	PermServerFiles = "server.files"

	maxSSHKeysPerUser = 20
	minRSAKeyBits     = 2048

	sftpPasswordLength   = 24
	sftpPasswordAlphabet = "abcdefghijkmnopqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789"

	// Failed logins: after sftpMaxFailures within sftpFailureWindow per
	// account (on one node) or per client address, further attempts are
	// refused without being checked.
	sftpMaxFailures   = 10
	sftpFailureWindow = 15 * time.Minute
	sftpFailPrefix    = "sftp:fail:"

	// SFTPShortIDLength is how much of the server ID goes into the username.
	SFTPShortIDLength = 8
)

// dummySFTPHash keeps a password check for an unknown user as slow as one
// for a known user.
var dummySFTPHash, _ = bcrypt.GenerateFromPassword([]byte("talepanel-sftp-dummy"), bcrypt.DefaultCost)

// SSHKey is one of a user's SFTP keys, as the panel shows it.
type SSHKey struct {
	ID          uuid.UUID  `json:"id"`
	Name        string     `json:"name"`
	KeyType     string     `json:"key_type"`
	Fingerprint string     `json:"fingerprint"`
	CreatedAt   time.Time  `json:"created_at"`
	LastUsedAt  *time.Time `json:"last_used_at,omitempty"`
}

// SFTPPasswordStatus says whether the user has an SFTP password.
type SFTPPasswordStatus struct {
	Set   bool       `json:"set"`
	SetAt *time.Time `json:"set_at,omitempty"`
}

// SFTPAuthRequest is what a node sends for a login attempt.
type SFTPAuthRequest struct {
	Username string `json:"username"`
	// "password" or "publickey". A public key arrives only after the node
	// verified the client's signature with it.
	Method    string `json:"method"`
	Password  string `json:"password,omitempty"`
	PublicKey string `json:"public_key,omitempty"`
	RemoteIP  string `json:"remote_ip,omitempty"`
}

// SFTPGrant is the answer to an accepted login.
type SFTPGrant struct {
	UserID   uuid.UUID `json:"user_id"`
	ServerID uuid.UUID `json:"server_id"`
	Username string    `json:"username"`
	// Credential names what the user signed in with ("key:<id>" or
	// "password:<set time>"); CheckSession ends the session once it is gone.
	Credential string `json:"credential"`
}

// SFTPSessionCheck is the node's periodic question for an open session.
type SFTPSessionCheck struct {
	UserID     uuid.UUID `json:"user_id"`
	ServerID   uuid.UUID `json:"server_id"`
	Credential string    `json:"credential"`
}

// SFTPConnectionInfo is what the Files tab shows for a server.
type SFTPConnectionInfo struct {
	// Available: the node reported a running SFTP server.
	Available bool   `json:"available"`
	Host      string `json:"host"`
	Port      int    `json:"port,omitempty"`
	Username  string `json:"username"`
	// HostKeyFingerprint lets users check the first connection.
	HostKeyFingerprint string `json:"host_key_fingerprint,omitempty"`
	HasKeys            bool   `json:"has_keys"`
	HasPassword        bool   `json:"has_password"`
}

// NodeSFTP is the SFTP state a node reports in its heartbeat.
type NodeSFTP struct {
	Enabled            bool   `json:"enabled"`
	Port               int    `json:"port,omitempty"`
	HostKeyFingerprint string `json:"host_key_fingerprint,omitempty"`
}

// SFTPService manages SFTP credentials and answers the nodes' login checks.
type SFTPService struct {
	db     *pgxpool.Pool
	rdb    *redis.Client
	perms  *PermissionService
	policy *SecurityPolicyService
	log    *zap.Logger
}

// NewSFTPService wires the service. policy may be nil (no staff 2FA rule).
func NewSFTPService(db *pgxpool.Pool, rdb *redis.Client, perms *PermissionService, policy *SecurityPolicyService, log *zap.Logger) *SFTPService {
	if log == nil {
		log = zap.NewNop()
	}
	return &SFTPService{db: db, rdb: rdb, perms: perms, policy: policy, log: log}
}

// ─── Keys ──────────────────────────────────────────────────────────────────

// ParseSSHPublicKey checks one public key in authorized_keys format
// ("ssh-ed25519 AAAA... comment") and returns it without the comment, its
// type and its SHA256 fingerprint. Ed25519, ECDSA and RSA (2048 bits or
// more) keys are accepted; options and more than one key are not.
func ParseSSHPublicKey(raw string) (normalized, keyType, fingerprint string, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 16<<10 {
		return "", "", "", ErrSSHKeyInvalid
	}
	pub, _, options, rest, perr := ssh.ParseAuthorizedKey([]byte(raw))
	if perr != nil || len(options) > 0 || strings.TrimSpace(string(rest)) != "" {
		return "", "", "", ErrSSHKeyInvalid
	}
	switch pub.Type() {
	case ssh.KeyAlgoED25519, ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoECDSA521:
	case ssh.KeyAlgoRSA:
		ck, ok := pub.(ssh.CryptoPublicKey)
		if !ok {
			return "", "", "", ErrSSHKeyInvalid
		}
		rk, ok := ck.CryptoPublicKey().(*rsa.PublicKey)
		if !ok || rk.N.BitLen() < minRSAKeyBits {
			return "", "", "", fmt.Errorf("%w: RSA keys need at least %d bits", ErrSSHKeyType, minRSAKeyBits)
		}
	default:
		return "", "", "", fmt.Errorf("%w: %s (use ed25519, ecdsa or rsa)", ErrSSHKeyType, pub.Type())
	}
	normalized = strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub)))
	return normalized, pub.Type(), ssh.FingerprintSHA256(pub), nil
}

// ListKeys returns the user's SSH keys, newest first.
func (s *SFTPService) ListKeys(ctx context.Context, userID uuid.UUID) ([]SSHKey, error) {
	rows, err := s.db.Query(ctx, `
		SELECT id, name, split_part(public_key, ' ', 1), fingerprint, created_at, last_used_at
		FROM user_ssh_keys WHERE user_id = $1 ORDER BY created_at DESC`, userID)
	if err != nil {
		return nil, fmt.Errorf("listing ssh keys: %w", err)
	}
	defer rows.Close()
	keys := []SSHKey{}
	for rows.Next() {
		var k SSHKey
		if err := rows.Scan(&k.ID, &k.Name, &k.KeyType, &k.Fingerprint, &k.CreatedAt, &k.LastUsedAt); err != nil {
			return nil, fmt.Errorf("scanning ssh key: %w", err)
		}
		keys = append(keys, k)
	}
	return keys, rows.Err()
}

// AddKey stores a public key for the user.
func (s *SFTPService) AddKey(ctx context.Context, userID uuid.UUID, name, raw string) (*SSHKey, error) {
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > 64 || strings.ContainsAny(name, "\r\n\t") {
		return nil, ErrSSHKeyName
	}
	normalized, keyType, fp, err := ParseSSHPublicKey(raw)
	if err != nil {
		return nil, err
	}

	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// Serialise per user so two parallel adds cannot pass the limit.
	if _, err := tx.Exec(ctx, `SELECT 1 FROM users WHERE id = $1 FOR UPDATE`, userID); err != nil {
		return nil, fmt.Errorf("locking user: %w", err)
	}
	var count int
	if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM user_ssh_keys WHERE user_id = $1`, userID).Scan(&count); err != nil {
		return nil, fmt.Errorf("counting ssh keys: %w", err)
	}
	if count >= maxSSHKeysPerUser {
		return nil, ErrSSHKeyLimit
	}
	k := SSHKey{Name: name, KeyType: keyType, Fingerprint: fp}
	err = tx.QueryRow(ctx, `
		INSERT INTO user_ssh_keys (user_id, name, public_key, fingerprint)
		VALUES ($1, $2, $3, $4)
		RETURNING id, created_at`, userID, name, normalized, fp).Scan(&k.ID, &k.CreatedAt)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return nil, ErrSSHKeyExists
		}
		return nil, fmt.Errorf("inserting ssh key: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit: %w", err)
	}
	s.audit(ctx, &userID, nil, "auth.ssh_key.added", map[string]any{"name": name, "fingerprint": fp})
	return &k, nil
}

// DeleteKey removes one of the user's keys. Open SFTP sessions signed in
// with it end at the node's next check.
func (s *SFTPService) DeleteKey(ctx context.Context, userID, keyID uuid.UUID) error {
	var name, fp string
	err := s.db.QueryRow(ctx,
		`DELETE FROM user_ssh_keys WHERE id = $1 AND user_id = $2 RETURNING name, fingerprint`,
		keyID, userID).Scan(&name, &fp)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrSSHKeyNotFound
	}
	if err != nil {
		return fmt.Errorf("deleting ssh key: %w", err)
	}
	s.audit(ctx, &userID, nil, "auth.ssh_key.removed", map[string]any{"name": name, "fingerprint": fp})
	return nil
}

// ─── Password ──────────────────────────────────────────────────────────────

// PasswordStatus says whether the user has an SFTP password.
func (s *SFTPService) PasswordStatus(ctx context.Context, userID uuid.UUID) (SFTPPasswordStatus, error) {
	var st SFTPPasswordStatus
	err := s.db.QueryRow(ctx,
		`SELECT sftp_password_hash IS NOT NULL, sftp_password_set_at FROM users WHERE id = $1`, userID).
		Scan(&st.Set, &st.SetAt)
	if err != nil {
		return st, fmt.Errorf("reading sftp password status: %w", err)
	}
	return st, nil
}

// NewPassword generates a new SFTP password, replaces the old one (ending
// sessions that used it) and returns it. It is shown once.
func (s *SFTPService) NewPassword(ctx context.Context, userID uuid.UUID) (string, error) {
	pw, err := randomSFTPPassword()
	if err != nil {
		return "", err
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(pw), bcrypt.DefaultCost)
	if err != nil {
		return "", fmt.Errorf("hashing: %w", err)
	}
	tag, err := s.db.Exec(ctx,
		`UPDATE users SET sftp_password_hash = $2, sftp_password_set_at = clock_timestamp() WHERE id = $1`,
		userID, string(hash))
	if err != nil {
		return "", fmt.Errorf("storing sftp password: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return "", ErrUserNotFound
	}
	s.audit(ctx, &userID, nil, "auth.sftp_password.set", map[string]any{})
	return pw, nil
}

// ClearPassword removes the SFTP password.
func (s *SFTPService) ClearPassword(ctx context.Context, userID uuid.UUID) error {
	if _, err := s.db.Exec(ctx,
		`UPDATE users SET sftp_password_hash = NULL, sftp_password_set_at = NULL WHERE id = $1`, userID); err != nil {
		return fmt.Errorf("clearing sftp password: %w", err)
	}
	s.audit(ctx, &userID, nil, "auth.sftp_password.removed", map[string]any{})
	return nil
}

func randomSFTPPassword() (string, error) {
	var b strings.Builder
	max := big.NewInt(int64(len(sftpPasswordAlphabet)))
	for range sftpPasswordLength {
		n, err := rand.Int(rand.Reader, max)
		if err != nil {
			return "", fmt.Errorf("random: %w", err)
		}
		b.WriteByte(sftpPasswordAlphabet[n.Int64()])
	}
	return b.String(), nil
}

// ─── Node side ─────────────────────────────────────────────────────────────

// SplitSFTPUsername splits "<user>.<short server id>". Panel usernames have
// no dots, so the last dot separates them.
func SplitSFTPUsername(login string) (username, shortID string, ok bool) {
	i := strings.LastIndexByte(login, '.')
	if i <= 0 || i == len(login)-1 {
		return "", "", false
	}
	username, shortID = login[:i], strings.ToLower(login[i+1:])
	if len(shortID) != SFTPShortIDLength || len(username) > 64 {
		return "", "", false
	}
	for _, c := range shortID {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return "", "", false
		}
	}
	return username, shortID, true
}

// SFTPUsername is the login for user on server.
func SFTPUsername(username string, serverID uuid.UUID) string {
	return username + "." + serverID.String()[:SFTPShortIDLength]
}

type sftpUser struct {
	models.User
	passwordHash *string
	passwordAt   *time.Time
}

// Authenticate checks a login attempt from node nodeID. Every refusal is
// ErrSFTPDenied, so the node (and the client) learns nothing about which
// part was wrong.
func (s *SFTPService) Authenticate(ctx context.Context, nodeID uuid.UUID, req SFTPAuthRequest) (*SFTPGrant, error) {
	username, shortID, ok := SplitSFTPUsername(req.Username)
	if !ok || (req.Method != "password" && req.Method != "publickey") {
		return nil, ErrSFTPDenied
	}
	userKey := sftpFailPrefix + "u:" + nodeID.String() + ":" + strings.ToLower(username)
	ipKey := ""
	if req.RemoteIP != "" {
		ipKey = sftpFailPrefix + "ip:" + req.RemoteIP
	}
	if s.tooManyFailures(ctx, userKey) || (ipKey != "" && s.tooManyFailures(ctx, ipKey)) {
		return nil, ErrSFTPDenied
	}

	user, err := s.userByName(ctx, username)
	if err != nil {
		return nil, err
	}

	credential, credOK := "", false
	switch req.Method {
	case "password":
		hash := dummySFTPHash
		if user != nil && user.passwordHash != nil {
			hash = []byte(*user.passwordHash)
		}
		match := req.Password != "" && len(req.Password) <= 128 &&
			bcrypt.CompareHashAndPassword(hash, []byte(req.Password)) == nil
		if match && user != nil && user.passwordHash != nil && user.passwordAt != nil {
			credOK = true
			credential = "password:" + strconv.FormatInt(user.passwordAt.UnixMicro(), 10)
		}
	case "publickey":
		if user != nil {
			keyID, kerr := s.matchKey(ctx, user.ID, req.PublicKey)
			if kerr != nil {
				return nil, kerr
			}
			if keyID != uuid.Nil {
				credOK = true
				credential = "key:" + keyID.String()
			}
		}
	}
	if !credOK {
		s.recordFailure(ctx, userKey)
		if ipKey != "" {
			s.recordFailure(ctx, ipKey)
		}
		return nil, ErrSFTPDenied
	}

	if !s.userMayUseSFTP(ctx, &user.User) {
		return nil, ErrSFTPDenied
	}
	serverID, err := s.serverByShortID(ctx, nodeID, shortID)
	if err != nil {
		if errors.Is(err, ErrSFTPServerMissing) {
			return nil, ErrSFTPDenied
		}
		return nil, err
	}
	allowed, err := s.perms.HasServerPermission(ctx, &user.User, serverID, PermServerFiles)
	if err != nil {
		return nil, err
	}
	if !allowed {
		return nil, ErrSFTPDenied
	}

	if s.rdb != nil {
		_ = s.rdb.Del(ctx, userKey).Err()
	}
	if keyID, isKey := strings.CutPrefix(credential, "key:"); isKey {
		_, _ = s.db.Exec(ctx, `UPDATE user_ssh_keys SET last_used_at = NOW() WHERE id = $1`, keyID)
	}
	payload := map[string]any{"method": req.Method}
	if req.RemoteIP != "" {
		payload["ip"] = req.RemoteIP
	}
	s.audit(ctx, &user.ID, &serverID, "server.sftp.login", payload)
	return &SFTPGrant{UserID: user.ID, ServerID: serverID, Username: user.Username, Credential: credential}, nil
}

// CheckSession answers whether an open session may continue: the user is
// still active, still holds server.files on the server (still on this
// node), and the key or password used to sign in is unchanged.
func (s *SFTPService) CheckSession(ctx context.Context, nodeID uuid.UUID, req SFTPSessionCheck) (bool, error) {
	var (
		u          sftpUser
		onNode     bool
		credential bool
	)
	err := s.db.QueryRow(ctx, `
		SELECT u.id, u.username, u.role, u.totp_enabled, u.is_active, u.sftp_password_set_at,
		       EXISTS (SELECT 1 FROM servers WHERE id = $2 AND node_id = $3)
		FROM users u WHERE u.id = $1`, req.UserID, req.ServerID, nodeID).
		Scan(&u.ID, &u.Username, &u.Role, &u.TOTPEnabled, &u.IsActive, &u.passwordAt, &onNode)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("loading sftp session user: %w", err)
	}
	if !onNode || !s.userMayUseSFTP(ctx, &u.User) {
		return false, nil
	}
	keyRaw, isKey := strings.CutPrefix(req.Credential, "key:")
	switch {
	case isKey:
		keyID, perr := uuid.Parse(keyRaw)
		if perr != nil {
			return false, nil
		}
		if err := s.db.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM user_ssh_keys WHERE id = $1 AND user_id = $2)`,
			keyID, u.ID).Scan(&credential); err != nil {
			return false, fmt.Errorf("checking ssh key: %w", err)
		}
	case strings.HasPrefix(req.Credential, "password:"):
		credential = u.passwordAt != nil &&
			req.Credential == "password:"+strconv.FormatInt(u.passwordAt.UnixMicro(), 10)
	}
	if !credential {
		return false, nil
	}
	return s.perms.HasServerPermission(ctx, &u.User, req.ServerID, PermServerFiles)
}

// ConnectionInfo returns what user needs to connect to serverID with an
// SFTP client. The caller has checked server.files.
func (s *SFTPService) ConnectionInfo(ctx context.Context, user *models.User, serverID uuid.UUID) (*SFTPConnectionInfo, error) {
	var (
		host    string
		sftpRaw []byte
	)
	err := s.db.QueryRow(ctx, `
		SELECT COALESCE(NULLIF(n.public_address, ''), n.fqdn, ''), n.metadata->'sftp'
		FROM servers sv JOIN nodes n ON n.id = sv.node_id
		WHERE sv.id = $1`, serverID).Scan(&host, &sftpRaw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrSFTPServerMissing
	}
	if err != nil {
		return nil, fmt.Errorf("loading sftp connection info: %w", err)
	}
	info := &SFTPConnectionInfo{Host: host, Username: SFTPUsername(user.Username, serverID)}
	var ns NodeSFTP
	if len(sftpRaw) > 0 && json.Unmarshal(sftpRaw, &ns) == nil && ns.Enabled && ns.Port > 0 {
		info.Available = true
		info.Port = ns.Port
		info.HostKeyFingerprint = ns.HostKeyFingerprint
	}
	if err := s.db.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM user_ssh_keys WHERE user_id = $1),
		       sftp_password_hash IS NOT NULL
		FROM users WHERE id = $1`, user.ID).Scan(&info.HasKeys, &info.HasPassword); err != nil {
		return nil, fmt.Errorf("loading sftp credentials: %w", err)
	}
	return info, nil
}

// userMayUseSFTP: active, and staff meet the staff 2FA rule (the same rule
// the panel applies; staff without required 2FA reach only their account).
func (s *SFTPService) userMayUseSFTP(ctx context.Context, u *models.User) bool {
	if !u.IsActive {
		return false
	}
	if models.RoleWeight(u.Role) >= models.RoleWeight(models.RoleAdmin) && !u.TOTPEnabled &&
		s.policy != nil && s.policy.RequireStaff2FA(ctx) {
		return false
	}
	return true
}

func (s *SFTPService) userByName(ctx context.Context, username string) (*sftpUser, error) {
	rows, err := s.db.Query(ctx, `
		SELECT id, username, role, totp_enabled, is_active, sftp_password_hash, sftp_password_set_at
		FROM users WHERE lower(username) = lower($1) LIMIT 2`, username)
	if err != nil {
		return nil, fmt.Errorf("loading sftp user: %w", err)
	}
	defer rows.Close()
	var found []*sftpUser
	for rows.Next() {
		u := &sftpUser{}
		if err := rows.Scan(&u.ID, &u.Username, &u.Role, &u.TOTPEnabled, &u.IsActive, &u.passwordHash, &u.passwordAt); err != nil {
			return nil, fmt.Errorf("scanning sftp user: %w", err)
		}
		found = append(found, u)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	switch len(found) {
	case 1:
		return found[0], nil
	case 0:
		return nil, nil
	}
	// Two accounts differ only in case: only the exact spelling counts.
	for _, u := range found {
		if u.Username == username {
			return u, nil
		}
	}
	return nil, nil
}

// matchKey returns the ID of the user's key equal to raw, or uuid.Nil.
func (s *SFTPService) matchKey(ctx context.Context, userID uuid.UUID, raw string) (uuid.UUID, error) {
	pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(strings.TrimSpace(raw)))
	if err != nil {
		return uuid.Nil, nil
	}
	normalized := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub)))
	var id uuid.UUID
	err = s.db.QueryRow(ctx, `
		SELECT id FROM user_ssh_keys
		WHERE user_id = $1 AND fingerprint = $2 AND public_key = $3`,
		userID, ssh.FingerprintSHA256(pub), normalized).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, nil
	}
	if err != nil {
		return uuid.Nil, fmt.Errorf("matching ssh key: %w", err)
	}
	return id, nil
}

// serverByShortID finds the one server on the node whose ID starts with
// shortID. Two matches (possible, if unlikely) refuse the login rather than
// pick one.
func (s *SFTPService) serverByShortID(ctx context.Context, nodeID uuid.UUID, shortID string) (uuid.UUID, error) {
	rows, err := s.db.Query(ctx, `
		SELECT id FROM servers WHERE node_id = $1 AND left(id::text, $2) = $3 LIMIT 2`,
		nodeID, SFTPShortIDLength, shortID)
	if err != nil {
		return uuid.Nil, fmt.Errorf("finding sftp server: %w", err)
	}
	defer rows.Close()
	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return uuid.Nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return uuid.Nil, err
	}
	if len(ids) != 1 {
		return uuid.Nil, ErrSFTPServerMissing
	}
	return ids[0], nil
}

func (s *SFTPService) tooManyFailures(ctx context.Context, key string) bool {
	if s.rdb == nil {
		return false
	}
	n, err := s.rdb.Get(ctx, key).Int()
	return err == nil && n >= sftpMaxFailures
}

func (s *SFTPService) recordFailure(ctx context.Context, key string) {
	if s.rdb == nil {
		return
	}
	pipe := s.rdb.TxPipeline()
	pipe.Incr(ctx, key)
	pipe.Expire(ctx, key, sftpFailureWindow)
	if _, err := pipe.Exec(ctx); err != nil {
		s.log.Warn("sftp: recording a failed login", zap.Error(err))
	}
}

// audit writes an activity log entry. serverID is set for server actions.
func (s *SFTPService) audit(ctx context.Context, userID, serverID *uuid.UUID, action string, payload map[string]any) {
	body, _ := json.Marshal(payload)
	targetType, targetID := "user", userID
	if serverID != nil {
		targetType, targetID = "servers", serverID
	}
	if _, err := s.db.Exec(ctx, `
		INSERT INTO activity_logs (id, user_id, server_id, action, target_type, target_id, payload, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7::jsonb, NOW())
	`, uuid.New(), userID, serverID, action, targetType, targetID, string(body)); err != nil {
		s.log.Warn("sftp audit insert failed", zap.String("action", action), zap.Error(err))
	}
}
