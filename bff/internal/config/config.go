package config

import (
	"os"
	"strings"
)

// Config holds all environment settings with 1:1 naming parity with the Dart
// saltmedia-bff container so existing node saltmedia-bff.env files work verbatim.
type Config struct {
	Port               string
	GoMeshURL          string
	GoAPIURL           string
	MeshRestURL        string
	MeshServiceKey     string
	ServiceRoleKey     string
	InternalHMACSecret string
	PublicBFFURL       string

	CloudflareAPIToken string
	CloudflareZoneID   string

	UpstashRedisURL   string
	UpstashRedisToken string

	SFXSignKey        string
	BunnyAccessKey    string
	BunnyLibraryID    string
	MediaMTXWhepOrigin string
	MediaMTXAPIOrigin  string

	FirebaseProjectID          string
	FirebaseWebAPIKey          string
	FirebaseAuthDomain         string
	FirebaseWebAppID           string
	FirebaseServiceAccountJSON string
	FirebaseServiceAccountEmail string
	FirebaseServiceAccountKey   string
	EmailRelayKey              string

	AsteriskAMIHost          string
	AsteriskAMIPort          string
	AsteriskAMIUser          string
	AsteriskAMISecret        string
	AsteriskConference       string
	AsteriskConferenceBridge string
	AsteriskConferenceUser   string
	AsteriskComrexEndpoint   string
	AsteriskStudioLabel      string
	RadioControlKey          string
	RadioRealtimeSync        string
}

func envOr(key, fallback string) string {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	return v
}

// FromEnv reads configuration from process environment variables.
func FromEnv() Config {
	goMeshURL := strings.TrimRight(envOr("GO_MESH_URL", "http://supabase-rest:3000"), "/")
	meshRestURL := strings.TrimRight(envOr("MESH_REST_URL", goMeshURL), "/")
	goAPIURL := strings.TrimRight(envOr("GO_API_URL", "http://supabase-api:8080/api/v1"), "/")
	firebaseProjectID := envOr("FIREBASE_PROJECT_ID", "salt-media-app1")
	whepOrigin := strings.TrimRight(envOr("MEDIAMTX_WHEP_ORIGIN", "http://139.144.77.47:8889"), "/")
	apiOrigin := strings.TrimRight(envOr("MEDIAMTX_API_ORIGIN", ""), "/")

	return Config{
		Port:               envOr("PORT", "8080"),
		GoMeshURL:          goMeshURL,
		GoAPIURL:           goAPIURL,
		MeshRestURL:        meshRestURL,
		MeshServiceKey:     strings.TrimSpace(os.Getenv("MESH_SERVICE_KEY")),
		ServiceRoleKey:     strings.TrimSpace(os.Getenv("SERVICE_ROLE_KEY")),
		InternalHMACSecret: envOr("INTERNAL_HMAC_SECRET", "default_saltmedia_mesh_secret_2026"),
		PublicBFFURL:       strings.TrimRight(envOr("PUBLIC_BFF_URL", "https://edge.solofx.net"), "/"),

		CloudflareAPIToken: strings.TrimSpace(os.Getenv("CLOUDFLARE_API_TOKEN")),
		CloudflareZoneID:   strings.TrimSpace(os.Getenv("CLOUDFLARE_ZONE_ID")),

		UpstashRedisURL:   strings.TrimRight(envOr("UPSTASH_REDIS_REST_URL", "https://easy-hyena-39416.upstash.io"), "/"),
		UpstashRedisToken: strings.TrimSpace(os.Getenv("UPSTASH_REDIS_REST_TOKEN")),

		SFXSignKey:         strings.TrimSpace(os.Getenv("SFX_SIGN_KEY")),
		BunnyAccessKey:     strings.TrimSpace(os.Getenv("BUNNY_ACCESS_KEY")),
		BunnyLibraryID:     envOr("BUNNY_LIBRARY_ID", "307069"),
		MediaMTXWhepOrigin: whepOrigin,
		MediaMTXAPIOrigin:  apiOrigin,

		FirebaseProjectID:           firebaseProjectID,
		FirebaseWebAPIKey:           strings.TrimSpace(os.Getenv("FIREBASE_WEB_API_KEY")),
		FirebaseAuthDomain:          envOr("FIREBASE_AUTH_DOMAIN", firebaseProjectID+".firebaseapp.com"),
		FirebaseWebAppID:            envOr("FIREBASE_WEB_APP_ID", "1:1040428211318:web:727b17c3191f4575aad357"),
		FirebaseServiceAccountJSON:  strings.TrimSpace(os.Getenv("FIREBASE_SERVICE_ACCOUNT_JSON")),
		FirebaseServiceAccountEmail: strings.TrimSpace(os.Getenv("FIREBASE_SERVICE_ACCOUNT_EMAIL")),
		FirebaseServiceAccountKey:   strings.TrimSpace(os.Getenv("FIREBASE_SERVICE_ACCOUNT_PRIVATE_KEY")),
		EmailRelayKey:               strings.TrimSpace(os.Getenv("EMAIL_RELAY_KEY")),

		AsteriskAMIHost:          strings.TrimSpace(os.Getenv("ASTERISK_AMI_HOST")),
		AsteriskAMIPort:          envOr("ASTERISK_AMI_PORT", "5039"),
		AsteriskAMIUser:          envOr("ASTERISK_AMI_USER", "stationcast-dev"),
		AsteriskAMISecret:        strings.TrimSpace(os.Getenv("ASTERISK_AMI_SECRET")),
		AsteriskConference:       envOr("ASTERISK_CONFERENCE", "presenters"),
		AsteriskConferenceBridge: envOr("ASTERISK_CONFERENCE_BRIDGE", "presenters_bridge"),
		AsteriskConferenceUser:   envOr("ASTERISK_CONFERENCE_USER", "comrex_user"),
		AsteriskComrexEndpoint:   envOr("ASTERISK_COMREX_ENDPOINT", "PJSIP/station"),
		AsteriskStudioLabel:      envOr("ASTERISK_STUDIO_LABEL", "Salt Live Conference"),
		RadioControlKey:          strings.TrimSpace(os.Getenv("RADIO_CONTROL_KEY")),
		RadioRealtimeSync:        strings.ToLower(strings.TrimSpace(os.Getenv("RADIO_REALTIME_SYNC"))),
	}
}

// SupabaseRPCURL builds the PostgREST RPC endpoint URL for either bare
// PostgREST (`http://supabase-rest:3000`) or nginx-proxied `/rest/v1` bases.
func (c Config) SupabaseRPCURL(rpcName string) string {
	return c.GoMeshURL + "/rpc/" + rpcName
}
