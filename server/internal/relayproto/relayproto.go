// Package relayproto defines the HTTP contract shared by hubs and the standalone push relay.
package relayproto

// PushRequest is what a hub posts to /relay/v1/push.
type PushRequest struct {
	Type       string         `json:"type"` // alert | background | liveactivity | voip
	Priority   string         `json:"priority,omitempty"`
	CollapseID string         `json:"collapse_id,omitempty"`
	Sealed     string         `json:"sealed,omitempty"` // alert / background / voip: base64 HPKE payload (pushcrypto)
	Token      string         `json:"token,omitempty"`  // liveactivity: the activity's or the push-to-start token
	APS        map[string]any `json:"aps,omitempty"`    // liveactivity
	TTL        int            `json:"ttl,omitempty"`    // VoIP expiry in seconds, 0 for DefaultVoIPTTL, capped at MaxVoIPTTL
}

const (
	VoIPTopicSuffix = ".voip" // PushKit tokens register under <bundle id>.voip.
	DefaultVoIPTTL  = 30
	MaxVoIPTTL      = 60
	MaxSealed       = 3800 // base64 characters, leaving room for the envelope within APNs' 4 KB
)

// PushTypes is the capability list returned by /relay/v1/health.
var PushTypes = []string{"alert", "background", "liveactivity", "voip"}

// ClampVoIPTTL normalizes a VoIP push TTL in seconds to DefaultVoIPTTL..MaxVoIPTTL.
func ClampVoIPTTL(ttl int) int {
	if ttl <= 0 {
		return DefaultVoIPTTL
	}
	return min(ttl, MaxVoIPTTL)
}

// RegisterRequest is exchanged for a grant at /relay/v1/register.
type RegisterRequest struct {
	APNSToken string `json:"apns_token"`
	Env       string `json:"env"`
	Topic     string `json:"topic"` // the bundle id, or "<bundle id>.voip" for a PushKit token
}
