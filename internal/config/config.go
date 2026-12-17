package config

import (
	"os"
	"time"

	"github.com/buildkite/go-crew-kit/envconfig"
	"github.com/buildkite/oci-accelerator/internal/hostport"
)

// ErrInvalid is wrapped by every error that reports invalid configuration,
// so callers can match it with [errors.Is]. Messages name the offending
// OCI_ACCELERATOR_* variable or file line where one applies, but never include
// configuration values.
var ErrInvalid = envconfig.ErrInvalid

// Defaults applied when the configuration omits a cache or peer setting.
const (
	DefaultCacheMaxBytes                  int64 = 32 << 30
	DefaultCacheMaxFills                        = 16
	DefaultCacheMaxEntries                      = 100000
	DefaultCacheFillTimeout                     = 10 * time.Minute
	DefaultCacheFillWaitTimeout                 = time.Second
	DefaultCacheMutableTTL                      = 30 * time.Second
	DefaultCacheAuthorizationTTL                = 30 * time.Second
	DefaultCacheAnonymousAuthorizationTTL       = 15 * time.Minute
	DefaultCacheMaxAuthorizationEntries         = 10000
	DefaultPeerHintRefreshTimeout               = time.Minute
	DefaultPeerHintRefreshInterval              = time.Minute
	DefaultPeerHintFullRefreshInterval          = time.Hour
)

// Config is the validated result of [Load]. Directory paths are absolute, with
// relative inputs resolved against the working directory. Bind addresses are
// validated and normalized.
type Config struct {
	Listen                string
	MetricsListen         string
	Registries            []hostport.HostPort
	RedirectAllowlist     []hostport.HostPort
	CADir                 string
	Cache                 Cache
	Peer                  Peer
	ObjectStore           ObjectStore
	DialTimeout           time.Duration
	TLSHandshakeTimeout   time.Duration
	ResponseHeaderTimeout time.Duration
	IdleTimeout           time.Duration
	ShutdownTimeout       time.Duration
	MaxConnections        int
	MaxLeafCertificates   int
}

// Cache holds the cache section of a [Config].
type Cache struct {
	Dir                       string
	MaxBytes                  int64
	MaxFills                  int
	MaxEntries                int
	FillTimeout               time.Duration
	FillWaitTimeout           time.Duration
	MutableTTL                time.Duration
	MutableShared             bool
	AuthorizationTTL          time.Duration
	AnonymousAuthorizationTTL time.Duration
	MaxAuthorizationEntries   int
}

// Peer holds peer discovery configuration. An empty Listen
// disables peer service.
type Peer struct {
	Listen                  string
	Advertise               string
	Seeds                   []string
	StateDir                string
	HintRefreshTimeout      time.Duration
	HintRefreshInterval     time.Duration
	HintFullRefreshInterval time.Duration
}

// ObjectStore locates the S3 bucket that shares cache entries. An empty
// Bucket disables it.
type ObjectStore struct {
	Bucket    string
	Prefix    string
	Endpoint  string
	PathStyle bool
}

type rawConfig struct {
	Listen                string
	MetricsListen         string
	MetricsAllowRemote    bool
	Registries            []string
	RedirectAllowlist     []string
	CADir                 string
	Cache                 Cache
	Peer                  Peer
	ObjectStore           ObjectStore
	DialTimeout           time.Duration
	TLSHandshakeTimeout   time.Duration
	ResponseHeaderTimeout time.Duration
	IdleTimeout           time.Duration
	ShutdownTimeout       time.Duration
	MaxConnections        int
	MaxLeafCertificates   int
}

// Load applies defaults, an optional explicitly selected dotenv file, then
// process environment overrides and validates the result. An empty path skips
// the file.
func Load(path string) (Config, error) {
	return load(path, os.LookupEnv)
}

func load(path string, lookup func(string) (string, bool)) (Config, error) {
	raw := defaults()
	loader := envconfig.Loader{Prefix: environmentPrefix, LookupEnv: lookup}
	if err := loader.Load(path, environmentSettings(&raw)); err != nil {
		return Config{}, err
	}

	return validate(raw)
}

func defaults() rawConfig {
	return rawConfig{
		Listen: "127.0.0.1:5128",

		Cache: Cache{
			MaxBytes:                  DefaultCacheMaxBytes,
			MaxFills:                  DefaultCacheMaxFills,
			MaxEntries:                DefaultCacheMaxEntries,
			FillTimeout:               DefaultCacheFillTimeout,
			FillWaitTimeout:           DefaultCacheFillWaitTimeout,
			MutableTTL:                DefaultCacheMutableTTL,
			MutableShared:             true,
			AuthorizationTTL:          DefaultCacheAuthorizationTTL,
			AnonymousAuthorizationTTL: DefaultCacheAnonymousAuthorizationTTL,
			MaxAuthorizationEntries:   DefaultCacheMaxAuthorizationEntries,
		},

		Peer: Peer{
			HintRefreshTimeout:      DefaultPeerHintRefreshTimeout,
			HintRefreshInterval:     DefaultPeerHintRefreshInterval,
			HintFullRefreshInterval: DefaultPeerHintFullRefreshInterval,
		},

		DialTimeout:           10 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		IdleTimeout:           2 * time.Minute,
		ShutdownTimeout:       15 * time.Second,
		MaxConnections:        256,
		MaxLeafCertificates:   256,
	}
}
