package coreapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const joinTTL = 10 * time.Minute

type JoinClaims struct {
	IssuanceID         uuid.UUID `json:"issuance_id"`
	NodeID             uuid.UUID `json:"node_id"`
	ClusterID          uuid.UUID `json:"cluster_id"`
	ExpectedSPKISHA256 string    `json:"expected_spki_sha256"`
	ExpiresAt          time.Time `json:"expires_at"`
}

var fingerprint = regexp.MustCompile(`^[0-9a-f]{64}$`)
var joinTokenFormat = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
var ErrJoinRejected = errors.New("join credential rejected")

func tokenKey(token string) string {
	sum := sha256.Sum256([]byte(token))
	return "kvmcloud:join:v1:" + hex.EncodeToString(sum[:])
}

// GenerateInstallToken stays disabled until the generated credential is accepted
// by both gRPC registration and HTTP enrollment with the same node binding.
func (a *API) GenerateInstallToken(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.Header("Pragma", "no-cache")
	c.Header("Referrer-Policy", "no-referrer")
	if _, ok := principal(c, "nodes:enroll", false); !ok {
		return
	}
	fail(c, http.StatusServiceUnavailable, "install_token_enrollment_unavailable")
}

// Do not implement consume as GET then DEL: two control-plane replicas race.
// Claim binding and consumption occur in one Redis operation.
const consumeJoinScript = `
local raw = redis.call('GET', KEYS[1])
if not raw then return false end
local claims = cjson.decode(raw)
if claims.node_id ~= ARGV[1] or claims.cluster_id ~= ARGV[2] then return false end
if claims.expected_spki_sha256 ~= '' and claims.expected_spki_sha256 ~= ARGV[3] then return false end
redis.call('DEL', KEYS[1])
return raw
`

// ConsumeJoinToken is not wired to registration yet. Keep issuance disabled
// until registration can supply and persist the matching node identity and TLS
// proof before consuming the token.
func (a *API) ConsumeJoinToken(ctx context.Context, token string, nodeID, clusterID uuid.UUID, spkiSHA256 string) (*JoinClaims, error) {
	if !joinTokenFormat.MatchString(token) || nodeID == uuid.Nil || clusterID == uuid.Nil ||
		!fingerprint.MatchString(spkiSHA256) {
		return nil, ErrJoinRejected
	}
	result, err := a.Redis.Eval(ctx, consumeJoinScript, []string{tokenKey(token)},
		nodeID.String(), clusterID.String(), spkiSHA256)
	if errors.Is(err, ErrCacheMiss) {
		return nil, ErrJoinRejected
	}
	if err != nil {
		return nil, err
	}
	raw, ok := result.(string)
	if !ok || raw == "" {
		return nil, ErrJoinRejected
	}
	var claims JoinClaims
	if json.Unmarshal([]byte(raw), &claims) != nil || claims.IssuanceID == uuid.Nil ||
		claims.NodeID != nodeID || claims.ClusterID != clusterID ||
		!claims.ExpiresAt.After(a.Now()) {
		return nil, ErrJoinRejected
	}
	return &claims, nil
}
