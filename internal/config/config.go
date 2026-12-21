package config

import (
	"os"
	"syscall"
	"time"

	"github.com/kelseyhightower/envconfig"
	"github.com/rs/zerolog"
	"gopkg.in/yaml.v3"
)

var Cfg *config

type config struct {
	Server struct {
		Enable_http bool   `yaml:"enable_http" envconfig:"ENABLE_HTTP"`
		Uds         bool   `yaml:"uds" envconfig:"UDS"`
		Uds_path    string `yaml:"uds_path" envconfig:"UDS_PATH"`
		Host        string `yaml:"host" envconfig:"HOST"`
		Port        string `yaml:"port" envconfig:"PORT"`
	} `yaml:"server"`
	LogLevel        string `yaml:"log_level" envconfig:"LOG_LEVEL"`
	Proxy           string `yaml:"proxy" envconfig:"PROXY"`
	Fallback_proxy  string `yaml:"fallback_proxy" envconfig:"FALLBACK_PROXY"`
	Http_client_ver int    `yaml:"http_client_version" envconfig:"HTTP_CLIENT_VERSION"`
	Ipv6_only       bool   `yaml:"ipv6_only" envconfig:"IPV6_ONLY"`
	// The IPv6 rotation proxy's session file (/dev/shm/ipv6_rotation_affinity.json);
	// with HTTP/3, a video's QUIC leaves from its session's address directly
	Source_state string `yaml:"source_state" envconfig:"SOURCE_STATE"`
	// The proxy's own address blocks (CIDRs): a URL that names no session
	// leaves from the address in its ip param when that address is in one
	Source_prefixes        []string `yaml:"source_prefixes" envconfig:"SOURCE_PREFIXES"`
	Video_cache_dir        string   `yaml:"video_cache_dir" envconfig:"VIDEO_CACHE_DIR"`
	Video_cache_gb         int64    `yaml:"video_cache_gb" envconfig:"VIDEO_CACHE_GB"`
	Video_cache_first_view bool     `yaml:"video_cache_first_view" envconfig:"VIDEO_CACHE_FIRST_VIEW"`
	Chunks_ahead           int      `yaml:"chunks_ahead" envconfig:"CHUNKS_AHEAD"`
	Quic_window_mb         uint64   `yaml:"quic_window_mb" envconfig:"QUIC_WINDOW_MB"`
	Companion              struct {
		// Used for videoplayback query encryption
		Secret_key string `yaml:"secret_key" envconfig:"SECRET_KEY"`
		// Where the companion's own /videoplayback is (e.g. "/companion"):
		// a request googlevideo refuses is redirected there, which asks for a
		// fresh URL. Empty: the 403 is passed on.
		Fallback_path string `yaml:"fallback_path" envconfig:"FALLBACK_PATH"`
	} `yaml:"companion"`
}

func LoadConfig() {
	output := zerolog.ConsoleWriter{Out: os.Stdout, TimeFormat: time.RFC3339}
	logLevel, _ := zerolog.ParseLevel("trace")
	logger := zerolog.New(output).With().Timestamp().Logger().Level(logLevel)

	config := &config{
		Server: struct {
			Enable_http bool   "yaml:\"enable_http\" envconfig:\"ENABLE_HTTP\""
			Uds         bool   "yaml:\"uds\" envconfig:\"UDS\""
			Uds_path    string "yaml:\"uds_path\" envconfig:\"UDS_PATH\""
			Host        string "yaml:\"host\" envconfig:\"HOST\""
			Port        string "yaml:\"port\" envconfig:\"PORT\""
		}{
			Enable_http: true,
			Uds:         true,
			Uds_path:    "/tmp/ytproxy-go.sock",
			Host:        "0.0.0.0",
			Port:        "8080",
		},
		Proxy:           "",
		Http_client_ver: 1,
		Ipv6_only:       false,
		LogLevel:        "info",
		Video_cache_gb:  50,
		Chunks_ahead:    4,
		Companion: struct {
			Secret_key    string "yaml:\"secret_key\" envconfig:\"SECRET_KEY\""
			Fallback_path string "yaml:\"fallback_path\" envconfig:\"FALLBACK_PATH\""
		}{
			Secret_key: "",
		},
	}

	loadConfigFile(config, &logger)
	loadEnv(config, &logger)
	checkConfig(config, &logger)

	Cfg = config
}

func checkConfig(config *config, logger *zerolog.Logger) {
	secretKey := config.Companion.Secret_key
	if len(secretKey) > 16 {
		logger.Fatal().Str("key", secretKey).Msg("The value of 'companion.secret_key' (YTPROXY_SECRET_KEY) needs to be a size of 16 characters.")
	}
}

func loadConfigFile(config *config, logger *zerolog.Logger) {
	configPath := "./config/config.yaml"
	loadConfigPathFromEnv(&configPath)

	configYaml, err := os.ReadFile(configPath)
	if err != nil {
		logger.Error().Err(err).Msg("failed to read config file, using default config")
		logger.Error().Msg("if you are using environment variables, you can ignore this error!")
		return
	}

	err = yaml.Unmarshal(configYaml, &config)
	if err != nil {
		logger.Warn().Err(err).Msg("failed unmarshal config file, maybe check the syntax of it!. using default config")
		logger.Error().Msg("if you are using environment variables, you can ignore this error!")
		return
	}
}

func loadConfigPathFromEnv(configPath *string) {
	configPathEnv, found := syscall.Getenv("YTPROXY_CONFIG_PATH")
	if found {
		*configPath = configPathEnv
	}
}

func loadEnv(config *config, logger *zerolog.Logger) {
	err := envconfig.Process("YTPROXY", config)
	if err != nil {
		logger.Fatal().Err(err).Msg("failed get environment variables for the configuration")
	}
}
