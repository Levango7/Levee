package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writeYAML is a tiny helper that writes content to a temp YAML file
// and returns its absolute path. The test is marked as failed on any
// IO error.
func writeYAML(t *testing.T, content string) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "config.yaml")
	require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
	return p
}

// minimalValidYAML returns a YAML document that exercises every
// section with legal values. It is intentionally explicit (no reliance
// on defaults) so we can detect regressions when defaults change.
func minimalValidYAML() string {
	return `# minimal valid config for tests
server:
  data_dir: /tmp/levee/data
  log_level: info
  log_format: text

database:
  driver: sqlite
  path: /tmp/levee/data/levee.db
  max_open_conns: 20
  max_idle_conns: 5
  conn_max_lifetime: 10m

log:
  level: debug
  format: json
  output: stdout

executor:
  default_concurrency: 10
  max_concurrency: 50
  connect_timeout: 5s
  exec_timeout: 60s
  rate_limit:
    per_target: 2
    per_channel: 10
    global: 20

channel:
  ssh:
    port: 22
    auth_method: key
    key_path: /tmp/levee/id_rsa
    known_hosts: /tmp/levee/known_hosts
    strict_host_check: true
    connect_timeout: 5s
    pool_size: 4
    become_method: sudo
    become_user: deploy
  winrm:
    port: 5985
    transport: negotiate
    connect_timeout: 5s
    pool_size: 2

approval:
  standard_timeout: 2h
  high_timeout: 4h
  emergency_supplement: 12h

audit:
  hash_chain: true
  worm_storage: false
  retention_days: 30
  export_format: json

lock:
  ttl: 30m
  retry_interval: 2s
  max_retry: 5

credential:
  encryption: aes256-gcm

notify:
  webhook:
    enabled: false
    url: ""
    timeout: 5s
    retry: 2

permission:
  default_team: ops
  default_env: staging

verify:
  prometheus_url: http://prometheus.internal:9090

inventory:
  patrol_interval_seconds: 60
`
}

// withEnv sets env vars for the duration of the test and restores the
// originals on cleanup. Keys must already be in final form (LEVEE_...).
func withEnv(t *testing.T, kv map[string]string) {
	t.Helper()
	for k, v := range kv {
		old, had := os.LookupEnv(k)
		require.NoError(t, os.Setenv(k, v))
		t.Cleanup(func() {
			if had {
				_ = os.Setenv(k, old)
			} else {
				_ = os.Unsetenv(k)
			}
		})
	}
}

func TestLoad_SecuritySensitiveFields(t *testing.T) {
	cfg, err := Load(writeYAML(t, minimalValidYAML()+`
security:
  sensitive_fields:
    - license_plate
    - VaultURI
`))
	require.NoError(t, err)
	assert.Equal(t, []string{"license_plate", "VaultURI"}, cfg.Security.SensitiveFields)

	// Absent section yields an empty (non-error) value; Validate never
	// existence-checks entries.
	cfg2, err := Load(writeYAML(t, minimalValidYAML()))
	require.NoError(t, err)
	assert.Empty(t, cfg2.Security.SensitiveFields)
}

// TestLoad_ChannelSSHDefaultsAreUnset pins the D-9 wiring's conservative
// default: an operator who never touched channel.ssh must keep the historical
// behaviour (target port, credential inference, channel 30s ceiling), so the
// shipped defaults are the zero values — not the channel's own defaults,
// which would silently change behaviour the moment the seam forwards them.
func TestLoad_ChannelSSHDefaultsAreUnset(t *testing.T) {
	cfg, err := Load(writeYAML(t, `server:
  data_dir: /tmp/levee/data
`))
	require.NoError(t, err)
	assert.Zero(t, cfg.Channel.SSH.Port, "port must ship unset so the target's own port wins")
	assert.Empty(t, cfg.Channel.SSH.AuthMethod, "auth_method must ship unset so the credential shape decides")
	assert.Zero(t, cfg.Channel.SSH.ConnectTimeout, "connect_timeout must ship unset so the channel's 30s ceiling holds")
}

// TestLoad_ChannelSSHConnectTimeoutSemantics pins the three timeout modes
// that the SSH transport already implements: zero keeps the channel default,
// a positive value overrides it, and a negative value disables the timeout.
func TestLoad_ChannelSSHConnectTimeoutSemantics(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value string
		want  time.Duration
	}{
		{name: "unset", value: "0s", want: 0},
		{name: "override", value: "45s", want: 45 * time.Second},
		{name: "disabled", value: "-1s", want: -time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Load(writeYAML(t, `server:
  data_dir: /tmp/levee/data
channel:
  ssh:
    connect_timeout: `+tc.value+`
`))
			require.NoError(t, err)
			assert.Equal(t, tc.want, cfg.Channel.SSH.ConnectTimeout)
			assert.NoError(t, Validate(cfg))
		})
	}
}

func TestLoad_ChannelSSHPoolSizeSemantics(t *testing.T) {
	for _, tc := range []struct {
		name    string
		value   string
		want    int
		wantErr bool
	}{
		{name: "unset", value: "0", want: 0},
		{name: "override", value: "7", want: 7},
		{name: "negative rejected", value: "-1", wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Load(writeYAML(t, `server:
  data_dir: /tmp/levee/data
channel:
  ssh:
    pool_size: `+tc.value+`
`))
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, cfg.Channel.SSH.PoolSize)
			assert.NoError(t, Validate(cfg))
		})
	}
}

func TestLoad_ValidFile(t *testing.T) {
	p := writeYAML(t, minimalValidYAML())
	cfg, err := Load(p)
	require.NoError(t, err)
	require.NotNil(t, cfg)

	// Spot-check a few fields across sections.
	assert.Equal(t, "/tmp/levee/data", cfg.Server.DataDir)
	assert.Equal(t, "info", cfg.Server.LogLevel)
	assert.Equal(t, "sqlite", cfg.Database.Driver)
	assert.Equal(t, "/tmp/levee/data/levee.db", cfg.Database.Path)
	assert.Equal(t, 20, cfg.Database.MaxOpenConns)
	assert.Equal(t, 10*time.Minute, cfg.Database.ConnMaxLifetime)
	assert.Equal(t, "debug", cfg.Log.Level) // explicitly overridden
	assert.Equal(t, 10, cfg.Executor.DefaultConcurrency)
	assert.Equal(t, 50, cfg.Executor.MaxConcurrency)
	assert.Equal(t, 5*time.Second, cfg.Executor.ConnectTimeout)
	assert.Equal(t, 2, cfg.Executor.RateLimit.PerTarget)
	assert.Equal(t, 22, cfg.Channel.SSH.Port)
	assert.Equal(t, "key", cfg.Channel.SSH.AuthMethod)
	assert.Equal(t, "sudo", cfg.Channel.SSH.BecomeMethod)
	assert.Equal(t, "deploy", cfg.Channel.SSH.BecomeUser)
	assert.Equal(t, 5985, cfg.Channel.WinRM.Port)
	assert.Equal(t, "negotiate", cfg.Channel.WinRM.Transport)
	assert.Equal(t, 2*time.Hour, cfg.Approval.StandardTimeout)
	assert.Equal(t, 30, cfg.Audit.RetentionDays)
	assert.Equal(t, "json", cfg.Audit.ExportFormat)
	assert.Equal(t, "sha256", cfg.Audit.DigestMode)
	assert.True(t, cfg.Audit.HashChain)
	assert.False(t, cfg.Audit.WormStorage)
	assert.Equal(t, 30*time.Minute, cfg.Lock.TTL)
	assert.False(t, cfg.Notify.Webhook.Enabled)
	assert.Equal(t, "ops", cfg.Permission.DefaultTeam)
	assert.Equal(t, "staging", cfg.Permission.DefaultEnv)
	assert.Equal(t, "http://prometheus.internal:9090", cfg.Verify.PrometheusURL)
	assert.Equal(t, 60, cfg.Inventory.PatrolIntervalSeconds)
}

func TestLoad_DefaultsOnly(t *testing.T) {
	// No file, no env — every field should fall back to defaults and
	// still pass validation.
	cfg, err := Load("")
	require.NoError(t, err)
	require.NotNil(t, cfg)

	assert.Equal(t, "info", cfg.Server.LogLevel)
	assert.Equal(t, "text", cfg.Server.LogFormat)
	assert.Equal(t, "sqlite", cfg.Database.Driver)
	assert.NotEmpty(t, cfg.Database.Path) // derived from data_dir
	assert.Equal(t, 50, cfg.Database.MaxOpenConns)
	assert.Equal(t, 10, cfg.Database.MaxIdleConns)
	assert.Equal(t, 30*time.Minute, cfg.Database.ConnMaxLifetime)
	assert.Equal(t, 50, cfg.Executor.DefaultConcurrency)
	assert.Equal(t, 200, cfg.Executor.MaxConcurrency)
	assert.Equal(t, 10*time.Second, cfg.Executor.ConnectTimeout)
	assert.Equal(t, 300*time.Second, cfg.Executor.ExecTimeout)
	assert.Equal(t, 5, cfg.Executor.RateLimit.PerTarget)
	assert.Equal(t, 50, cfg.Executor.RateLimit.PerChannel)
	assert.Equal(t, 100, cfg.Executor.RateLimit.Global)
	assert.Zero(t, cfg.Channel.SSH.Port)
	assert.Empty(t, cfg.Channel.SSH.AuthMethod)
	assert.Zero(t, cfg.Channel.SSH.ConnectTimeout)
	assert.True(t, cfg.Channel.SSH.StrictHostCheck)
	assert.Zero(t, cfg.Channel.SSH.PoolSize, "pool_size must ship unset so direct pools keep their historical default")
	assert.Empty(t, cfg.Channel.SSH.BecomeMethod, "become must be disabled by default")
	assert.Empty(t, cfg.Channel.SSH.BecomeUser)
	// D-9: WinRM defaults are "unset" so the channel keeps its historical
	// values (port 5985/5986 by HTTPS, negotiate, 30s, pool 3).
	assert.Zero(t, cfg.Channel.WinRM.Port)
	assert.Empty(t, cfg.Channel.WinRM.Transport)
	assert.Zero(t, cfg.Channel.WinRM.ConnectTimeout)
	assert.Zero(t, cfg.Channel.WinRM.PoolSize)
	assert.Equal(t, 4*time.Hour, cfg.Approval.StandardTimeout)
	assert.Equal(t, 8*time.Hour, cfg.Approval.HighTimeout)
	assert.Equal(t, 24*time.Hour, cfg.Approval.EmergencySupplement)
	assert.Equal(t, 90, cfg.Audit.RetentionDays)
	assert.Equal(t, "json", cfg.Audit.ExportFormat)
	assert.Equal(t, "sha256", cfg.Audit.DigestMode)
	assert.True(t, cfg.Audit.HashChain)
	assert.True(t, cfg.Audit.WormStorage)
	assert.Equal(t, time.Hour, cfg.Lock.TTL)
	assert.Equal(t, 5*time.Second, cfg.Lock.RetryInterval)
	assert.Equal(t, 10, cfg.Lock.MaxRetry)
	assert.Equal(t, "aes256-gcm", cfg.Credential.Encryption)
	assert.False(t, cfg.Notify.Webhook.Enabled)
	assert.Equal(t, 3, cfg.Notify.Webhook.Retry)
	assert.Equal(t, "default", cfg.Permission.DefaultTeam)
	assert.Equal(t, "dev", cfg.Permission.DefaultEnv)
	assert.Empty(t, cfg.Verify.PrometheusURL, "verify.prometheus_url must default to empty (gates disabled)")
	assert.Equal(t, 0, cfg.Inventory.PatrolIntervalSeconds, "patrol loop must be disabled by default")
}

func TestLoad_EnvOverride(t *testing.T) {
	p := writeYAML(t, minimalValidYAML())

	withEnv(t, map[string]string{
		"LEVEE_SERVER_LOG_LEVEL":                  "error",
		"LEVEE_DATABASE_PATH":                     "/tmp/levee/override.db",
		"LEVEE_EXECUTOR_MAX_CONCURRENCY":          "777",
		"LEVEE_CHANNEL_SSH_PORT":                  "2222",
		"LEVEE_CHANNEL_SSH_BECOME_USER":           "deploy",
		"LEVEE_AUDIT_RETENTION_DAYS":              "7",
		"LEVEE_PERMISSION_DEFAULT_ENV":            "prod",
		"LEVEE_INVENTORY_PATROL_INTERVAL_SECONDS": "120",
	})

	cfg, err := Load(p)
	require.NoError(t, err)
	require.NotNil(t, cfg)

	assert.Equal(t, "error", cfg.Server.LogLevel)
	assert.Equal(t, "/tmp/levee/override.db", cfg.Database.Path)
	assert.Equal(t, 777, cfg.Executor.MaxConcurrency)
	assert.Equal(t, 2222, cfg.Channel.SSH.Port)
	assert.Equal(t, "deploy", cfg.Channel.SSH.BecomeUser)
	assert.Equal(t, 7, cfg.Audit.RetentionDays)
	assert.Equal(t, "prod", cfg.Permission.DefaultEnv)
	assert.Equal(t, 120, cfg.Inventory.PatrolIntervalSeconds)

	// Non-overridden fields keep their file values.
	assert.Equal(t, "/tmp/levee/data", cfg.Server.DataDir)
	assert.Equal(t, 10, cfg.Executor.DefaultConcurrency)
}

func TestLoad_EnvOverrideOnly(t *testing.T) {
	// No file — env + defaults only. Validates that AutomaticEnv works
	// without a config file present.
	withEnv(t, map[string]string{
		"LEVEE_SERVER_DATA_DIR":              "/tmp/levee/envonly",
		"LEVEE_SERVER_LOG_LEVEL":             "warn",
		"LEVEE_DATABASE_PATH":                "/tmp/levee/envonly.db",
		"LEVEE_EXECUTOR_DEFAULT_CONCURRENCY": "9",
	})

	cfg, err := Load("")
	require.NoError(t, err)
	require.NotNil(t, cfg)

	assert.Equal(t, "/tmp/levee/envonly", cfg.Server.DataDir)
	assert.Equal(t, "warn", cfg.Server.LogLevel)
	assert.Equal(t, "/tmp/levee/envonly.db", cfg.Database.Path)
	assert.Equal(t, 9, cfg.Executor.DefaultConcurrency)
}

func TestLoad_FileNotFound(t *testing.T) {
	_, err := Load(filepath.Join(t.TempDir(), "does-not-exist.yaml"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "config file not found")
}

func TestLoad_UnsupportedExtension(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "config.toml")
	require.NoError(t, os.WriteFile(p, []byte("x = 1"), 0o644))

	_, err := Load(p)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "unsupported config extension")
}

func TestLoad_DirectoryPath(t *testing.T) {
	dir := t.TempDir()
	_, err := Load(dir)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "directory")
}

func TestLoad_MalformedYAML(t *testing.T) {
	p := writeYAML(t, "server: [this is not valid yaml\n  - broken")
	_, err := Load(p)
	require.Error(t, err)
}

func TestValidate_InvalidLogLevel(t *testing.T) {
	cfg, err := Load(writeYAML(t, minimalValidYAML()))
	require.NoError(t, err)

	cfg.Server.LogLevel = "trace"
	err = Validate(cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "server.log_level")
}

func TestValidate_InvalidLogFormat(t *testing.T) {
	cfg, err := Load(writeYAML(t, minimalValidYAML()))
	require.NoError(t, err)

	cfg.Server.LogFormat = "xml"
	err = Validate(cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "server.log_format")
}

// TestValidate_InvalidDBDriver uses "mysql" as the unsupported driver. It used
// to use "postgres", which stopped being an example of "invalid" the moment
// PostgreSQL became a real backend; a driver the program does not implement at
// all is what this switch has to refuse.
func TestValidate_InvalidDBDriver(t *testing.T) {
	cfg, err := Load(writeYAML(t, minimalValidYAML()))
	require.NoError(t, err)

	cfg.Database.Driver = "mysql"
	err = Validate(cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "database.driver")
	assert.Contains(t, err.Error(), "must be one of sqlite|postgres")
}

func TestValidate_PostgresDriverRequiresDSN(t *testing.T) {
	cfg, err := Load(writeYAML(t, minimalValidYAML()))
	require.NoError(t, err)

	cfg.Database.Driver = "postgres"
	cfg.Database.DSN = ""
	err = Validate(cfg)
	require.Error(t, err, "postgres without a DSN must not validate: every opener would then have nothing to dial")
	assert.Contains(t, err.Error(), "database.dsn is required")
}

func TestValidate_PostgresDriverWithDSNIsAccepted(t *testing.T) {
	cfg, err := Load(writeYAML(t, minimalValidYAML()))
	require.NoError(t, err)

	cfg.Database.Driver = "postgres"
	cfg.Database.DSN = "postgres://levee:s3cr3t@db.internal:5432/levee?sslmode=require"
	require.NoError(t, Validate(cfg))
}

// A DSN under the sqlite driver is refused rather than ignored. Silently
// accepting it would leave credentials in a deployment file that do nothing,
// and an operator who believes they configured PostgreSQL.
func TestValidate_SQLiteDriverRejectsDSN(t *testing.T) {
	cfg, err := Load(writeYAML(t, minimalValidYAML()))
	require.NoError(t, err)

	cfg.Database.Driver = "sqlite"
	cfg.Database.DSN = "postgres://levee:s3cr3t@db.internal:5432/levee"
	err = Validate(cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "database.dsn is only used when database.driver = postgres")
}

func TestValidate_DSNReadFromYAML(t *testing.T) {
	cfg, err := Load(writeYAML(t, "database:\n  driver: postgres\n  dsn: 'postgres://levee@127.0.0.1:5432/levee'\n"))
	require.NoError(t, err)
	assert.Equal(t, "postgres", cfg.Database.Driver)
	assert.Equal(t, "postgres://levee@127.0.0.1:5432/levee", cfg.Database.DSN)
	require.NoError(t, Validate(cfg))
}

func TestStoreLocationFollowsDriver(t *testing.T) {
	sqlite := DatabaseConfig{Driver: "sqlite", Path: "/var/lib/levee/levee.db"}
	assert.Equal(t, "/var/lib/levee/levee.db", sqlite.StoreLocation())

	pg := DatabaseConfig{Driver: "postgres", Path: "/var/lib/levee/levee.db",
		DSN: "postgres://levee:s3cr3t@db.internal:5432/levee"}
	assert.Equal(t, "postgres@db.internal:5432/levee", pg.StoreLocation(),
		"a postgres deployment must not be reported by the file path it does not use")
}

func TestValidate_IdleExceedsOpen(t *testing.T) {
	cfg, err := Load(writeYAML(t, minimalValidYAML()))
	require.NoError(t, err)

	cfg.Database.MaxOpenConns = 5
	cfg.Database.MaxIdleConns = 10
	err = Validate(cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "max_idle_conns")
}

func TestValidate_ConcurrencyRange(t *testing.T) {
	cfg, err := Load(writeYAML(t, minimalValidYAML()))
	require.NoError(t, err)

	cfg.Executor.DefaultConcurrency = 100
	cfg.Executor.MaxConcurrency = 50
	err = Validate(cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "default_concurrency")
}

func TestValidate_InvalidSSHPort(t *testing.T) {
	cfg, err := Load(writeYAML(t, minimalValidYAML()))
	require.NoError(t, err)

	cfg.Channel.SSH.Port = 70000
	err = Validate(cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "ssh.port")
}

func TestValidate_SSHKeyRequiredForKeyAuth(t *testing.T) {
	cfg, err := Load(writeYAML(t, minimalValidYAML()))
	require.NoError(t, err)

	cfg.Channel.SSH.AuthMethod = "key"
	cfg.Channel.SSH.KeyPath = ""
	err = Validate(cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "key_path")
}

func TestValidate_SSHPasswordAuthNoKeyNeeded(t *testing.T) {
	cfg, err := Load(writeYAML(t, minimalValidYAML()))
	require.NoError(t, err)

	cfg.Channel.SSH.AuthMethod = "password"
	cfg.Channel.SSH.KeyPath = ""
	err = Validate(cfg)
	require.NoError(t, err)
}

func TestValidate_InvalidWinRMTransport(t *testing.T) {
	cfg, err := Load(writeYAML(t, minimalValidYAML()))
	require.NoError(t, err)

	cfg.Channel.WinRM.Transport = "kerberos"
	err = Validate(cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "winrm.transport")
	// The vocabulary flipped on 2026-11-18: the channel implements
	// negotiate|ntlm, so kerberos — which the old config accepted and the
	// channel never implemented — is now the refused spelling, and ntlm is
	// accepted (pinned by TestLoad_WinRMTransportVocabulary above).
}

func TestValidate_InvalidSSHBecomeMethod(t *testing.T) {
	cfg, err := Load(writeYAML(t, minimalValidYAML()))
	require.NoError(t, err)

	cfg.Channel.SSH.BecomeMethod = "runas"
	err = Validate(cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "become_method")

	// Empty (disabled) and sudo are the only accepted values.
	cfg.Channel.SSH.BecomeMethod = ""
	require.NoError(t, Validate(cfg))
	cfg.Channel.SSH.BecomeMethod = "sudo"
	require.NoError(t, Validate(cfg))
}

func TestValidate_NegativePatrolInterval(t *testing.T) {
	cfg, err := Load(writeYAML(t, minimalValidYAML()))
	require.NoError(t, err)

	cfg.Inventory.PatrolIntervalSeconds = -1
	err = Validate(cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "patrol_interval_seconds")

	// Zero is legal: it disables the patrol loop.
	cfg.Inventory.PatrolIntervalSeconds = 0
	require.NoError(t, Validate(cfg))
}

func TestValidate_WebhookEnabledRequiresURL(t *testing.T) {
	cfg, err := Load(writeYAML(t, minimalValidYAML()))
	require.NoError(t, err)

	cfg.Notify.Webhook.Enabled = true
	cfg.Notify.Webhook.URL = ""
	err = Validate(cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "webhook.url")
}

func TestValidate_WebhookDisabledNoURLNeeded(t *testing.T) {
	cfg, err := Load(writeYAML(t, minimalValidYAML()))
	require.NoError(t, err)

	cfg.Notify.Webhook.Enabled = false
	cfg.Notify.Webhook.URL = ""
	err = Validate(cfg)
	require.NoError(t, err)
}

func TestValidate_InvalidExportFormat(t *testing.T) {
	cfg, err := Load(writeYAML(t, minimalValidYAML()))
	require.NoError(t, err)

	cfg.Audit.ExportFormat = "xml"
	err = Validate(cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "export_format")
}

func TestValidate_InvalidAuditDigestMode(t *testing.T) {
	cfg, err := Load(writeYAML(t, minimalValidYAML()))
	require.NoError(t, err)

	cfg.Audit.DigestMode = "md5"
	err = Validate(cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "digest_mode")
}

func TestValidate_ValidAuditDigestModes(t *testing.T) {
	for _, mode := range []string{"", "sha256", "sm3"} {
		cfg, err := Load(writeYAML(t, minimalValidYAML()))
		require.NoError(t, err)
		cfg.Audit.DigestMode = mode
		assert.NoError(t, Validate(cfg), "mode %q must be accepted", mode)
	}
}

func TestValidate_MultipleProblemsReported(t *testing.T) {
	cfg, err := Load(writeYAML(t, minimalValidYAML()))
	require.NoError(t, err)

	cfg.Server.LogLevel = "trace"
	cfg.Database.Driver = "mysql"
	cfg.Channel.SSH.Port = 70000
	cfg.Permission.DefaultTeam = ""

	err = Validate(cfg)
	require.Error(t, err)
	msg := err.Error()
	assert.Contains(t, msg, "server.log_level")
	assert.Contains(t, msg, "database.driver")
	assert.Contains(t, msg, "ssh.port")
	assert.Contains(t, msg, "default_team")
}

func TestLoad_HomeExpansion(t *testing.T) {
	home, err := os.UserHomeDir()
	require.NoError(t, err)

	p := writeYAML(t, `server:
  data_dir: ~/levee-test-data
  log_level: info
  log_format: text
channel:
  ssh:
    auth_method: password
`)
	cfg, err := Load(p)
	require.NoError(t, err)

	assert.Equal(t, filepath.Join(home, "levee-test-data"), cfg.Server.DataDir)
	// Database path derived from expanded data_dir.
	assert.Contains(t, cfg.Database.Path, "levee-test-data")
}

// TestLoad_LogOutputHomeExpansion pins the one piece of path handling the
// log.output field owns: `~/…` is expanded like every other path field, so
// the log file lands under the operator's home instead of a literal "~"
// directory in the working directory.
func TestLoad_LogOutputHomeExpansion(t *testing.T) {
	home, err := os.UserHomeDir()
	require.NoError(t, err)

	p := writeYAML(t, `server:
  data_dir: /tmp/levee/data
log:
  output: ~/levee-test-output.log
`)
	cfg, err := Load(p)
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(home, "levee-test-output.log"), cfg.Log.Output)
}

func TestLoad_LogMirrorsServerWhenAbsent(t *testing.T) {
	// config.yaml has no top-level `log:` section; log.level/format
	// should mirror server.log_level/log_format.
	p := writeYAML(t, `server:
  data_dir: /tmp/levee/data
  log_level: warn
  log_format: json
channel:
  ssh:
    auth_method: password
`)
	cfg, err := Load(p)
	require.NoError(t, err)

	assert.Equal(t, "warn", cfg.Log.Level)
	assert.Equal(t, "json", cfg.Log.Format)
}

func TestLoad_SSHAuthMethodKeyPlusPassword(t *testing.T) {
	// The channel has always implemented "try the key, then fall back to the
	// password". Before the D-9 wiring, the config validator refused these
	// modes and the field itself was not forwarded, so they were unreachable
	// from configuration. internal/channel/ssh/config_vocabulary_test.go pins
	// the two vocabularies together; this one pins the config side.
	for _, method := range SSHAuthMethods() {
		p := writeYAML(t, `server:
  data_dir: /tmp/levee/data
channel:
  ssh:
    auth_method: `+method+`
`)
		cfg, err := Load(p)
		require.NoErrorf(t, err, "auth_method %q must load", method)
		assert.Equalf(t, method, cfg.Channel.SSH.AuthMethod, "auth_method %q did not round-trip", method)
		assert.Emptyf(t, Validate(cfg), "auth_method %q must validate", method)
	}
}

func TestLoad_KeyPathNotRequiredForKeyPlusPassword(t *testing.T) {
	// key_path is required only when the key IS the method. For key+password a
	// credential carrying only a password degrades to password, which is the
	// point of the mode — demanding a key would make it unusable for the
	// deployment that needs it.
	p := writeYAML(t, `server:
  data_dir: /tmp/levee/data
channel:
  ssh:
    auth_method: key+password
`)
	cfg, err := Load(p)
	require.NoError(t, err)
	assert.Empty(t, Validate(cfg),
		"key_path must not be required for key+password (the key is an attempt, not the method)")
}

func TestLoad_KeyPathDefaultsForBareKeySoTheRuleCannotFire(t *testing.T) {
	// 这条测试的名字就是说清一件事：`key_path is required when auth_method=key`
	// 这条校验**在 Load() 路径上永远不会触发**——`channel.ssh.key_path` 有默认值
	// `~/.ssh/id_rsa`（setDefaults），所以从文件加载出来的 Config 必然非空。
	//
	// 这不是把它删掉的理由：Validate 是导出函数，手工构造的 Config（SDK、测试、
	// 其它入口）仍会走到它。但把它当成「用户在配置里漏写 key_path 时会被拦住」
	// 是误读——真实行为是**静默采纳默认值**。这里把这件事实钉住，免得后人
	// 误以为这条规则在保护配置文件。
	p := writeYAML(t, `server:
  data_dir: /tmp/levee/data
channel:
  ssh:
    auth_method: key
`)
	cfg, err := Load(p)
	require.NoError(t, err)
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	assert.Equal(t, filepath.Join(home, ".ssh/id_rsa"), cfg.Channel.SSH.KeyPath,
		"Load silently supplies the default AND expands the ~ — an operator who omits key_path gets no warning")
	require.NoError(t, Validate(cfg),
		"through Load the rule cannot fire, because the default already filled key_path")
}

func TestValidate_KeyPathRequiredForAnInMemoryConfig(t *testing.T) {
	// The path where the rule DOES fire: a Config built in code with auth_method
	// key and no key_path. Pinned so the guard is known to be live on that side.
	err := Validate(&Config{
		Server:   ServerConfig{DataDir: "/tmp/levee-test"},
		Database: DatabaseConfig{Driver: "sqlite", Path: "/tmp/levee-test/x.db"},
		Channel:  ChannelConfig{SSH: SSHConfig{Port: 22, AuthMethod: "key"}},
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "key_path is required",
		"an in-memory Config that claims key auth with no key must be refused here rather than at dial time")
}

// SA-019: state.sqlite_synchronous default, override and validation.// SA-019: state.sqlite_synchronous default, override and validation.

func TestLoad_StateSQLiteSynchronousDefault(t *testing.T) {
	p := writeYAML(t, `server:
  data_dir: /tmp/levee/data
`)
	cfg, err := Load(p)
	require.NoError(t, err)
	assert.Equal(t, "normal", cfg.State.SQLiteSynchronous)
	require.NoError(t, Validate(cfg))
}

func TestLoad_StateSQLiteSynchronousOverride(t *testing.T) {
	p := writeYAML(t, `server:
  data_dir: /tmp/levee/data
state:
  sqlite_synchronous: full
`)
	cfg, err := Load(p)
	require.NoError(t, err)
	assert.Equal(t, "full", cfg.State.SQLiteSynchronous)
	require.NoError(t, Validate(cfg))
}

func TestValidate_StateSQLiteSynchronousInvalid(t *testing.T) {
	cfg, err := Load(writeYAML(t, minimalValidYAML()))
	require.NoError(t, err)

	cfg.State.SQLiteSynchronous = "always"
	err = Validate(cfg)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "state.sqlite_synchronous")
}

func TestLoad_ChatOpsPlatformVocabulary(t *testing.T) {
	// The platform field used to carry two vocabularies: the CLI accepted
	// "lark" / "dingding" / "dd" (case-insensitively, whitespace-tolerantly)
	// through chatops.ParsePlatform, while the serve config path switched on
	// the raw string and accepted exactly three spellings — so a bot
	// configured as `platform: lark` worked from the CLI and refused to boot
	// the server. internal/chatops/config_vocabulary_test.go pins the two
	// lists together; this one pins the config side.
	for _, platform := range ChatOpsPlatforms() {
		p := writeYAML(t, `server:
  data_dir: /tmp/levee/data
notify:
  chatops:
    enabled: true
    bots:
      - platform: `+platform+`
        name: approvals
        webhook_url: https://example.invalid/hook
`)
		cfg, err := Load(p)
		require.NoErrorf(t, err, "platform %q must load", platform)
		require.Len(t, cfg.Notify.ChatOps.Bots, 1)
		assert.Equalf(t, platform, cfg.Notify.ChatOps.Bots[0].Platform,
			"platform %q did not round-trip", platform)
		assert.Emptyf(t, Validate(cfg), "platform %q must validate", platform)
	}
}

func TestValidate_RejectsUnknownChatOpsPlatform(t *testing.T) {
	p := writeYAML(t, `server:
  data_dir: /tmp/levee/data
notify:
  chatops:
    enabled: true
    bots:
      - platform: teams
        name: approvals
        webhook_url: https://example.invalid/hook
`)
	_, err := Load(p)
	require.Error(t, err, "an unknown platform must fail the load, naming the bot")
	assert.Contains(t, err.Error(), "notify.chatops.bots[0].platform")
	assert.Contains(t, err.Error(), "teams")
	// The message must carry the accepted vocabulary, read from the same
	// list the validation uses.
	for _, platform := range ChatOpsPlatforms() {
		assert.Containsf(t, err.Error(), platform,
			"the refusal must list the accepted spelling %q", platform)
	}
}

func TestValidate_IgnoresChatOpsPlatformWhenDisabled(t *testing.T) {
	// A disabled mirror installs nothing, so refusing to boot over a
	// half-written draft would be a regression rather than a safety gain.
	p := writeYAML(t, `server:
  data_dir: /tmp/levee/data
notify:
  chatops:
    enabled: false
    bots:
      - platform: teams
        name: approvals
        webhook_url: https://example.invalid/hook
`)
	cfg, err := Load(p)
	require.NoError(t, err)
	assert.Empty(t, Validate(cfg),
		"a disabled chatops section must not block the boot over a draft platform")
}

func TestLoad_WinRMTransportVocabulary(t *testing.T) {
	// channel.winrm.transport used to carry two vocabularies: the config
	// accepted negotiate|kerberos, while internal/channel/winrm implements
	// negotiate|ntlm (Create's switch + the TransportNTLM constant). An
	// operator who trusted the validator could write `transport: kerberos`,
	// boot fine, and then fail every connection with
	// `winrm: unsupported transport "kerberos"` — while `transport: ntlm`,
	// which the channel runs, was refused at validation time.
	// internal/channel/winrm/transport_vocabulary_test.go pins the channel
	// side; this one pins the config side.
	for _, transport := range WinRMTransports() {
		p := writeYAML(t, `server:
  data_dir: /tmp/levee/data
channel:
  winrm:
    transport: `+transport+`
`)
		cfg, err := Load(p)
		require.NoErrorf(t, err, "transport %q must load", transport)
		assert.Equalf(t, transport, cfg.Channel.WinRM.Transport,
			"transport %q did not round-trip", transport)
		assert.Emptyf(t, Validate(cfg), "transport %q must validate", transport)
	}
}

func TestValidate_RejectsUnknownWinRMTransport(t *testing.T) {
	p := writeYAML(t, `server:
  data_dir: /tmp/levee/data
channel:
  winrm:
    transport: kerberos
`)
	_, err := Load(p)
	require.Error(t, err, "kerberos is not implemented by the channel; the config must refuse it")
	assert.Contains(t, err.Error(), "channel.winrm.transport")
	assert.Contains(t, err.Error(), "kerberos")
	// The message must carry the accepted vocabulary, read from the same
	// list the validation uses — never a hand-copied one.
	for _, transport := range WinRMTransports() {
		assert.Containsf(t, err.Error(), transport,
			"the refusal must list the accepted spelling %q", transport)
	}
}
