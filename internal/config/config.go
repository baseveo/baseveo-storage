// Package config reads the storage service settings from environment variables.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/baseveo/baseveo-go/gatewayauth"
)

const defaultMaxFileSize = 50 << 20

// Where file contents are kept.
const (
	BackendDisk = "disk"
	BackendS3   = "s3"
)

// prefixPattern accepts folders such as baseveo/ or projects/one/.
var prefixPattern = regexp.MustCompile(`^([A-Za-z0-9._-]+/)*$`)

// Config holds the storage service settings.
type Config struct {
	Port string
	// DatabaseURL connects as the login role requests run from, which can reach nothing but
	// the three request roles.
	DatabaseURL string
	// OwnerDatabaseURL connects as the owner of the storage schema: for the migrations, and
	// for the service's own queries, which run no project SQL.
	OwnerDatabaseURL string
	// GatewaySecret is what the gateway sends to show that a request comes from it.
	GatewaySecret string
	// Backend is BackendDisk or BackendS3.
	Backend string
	// StoragePath is the folder of the contents, or with BackendS3 of the uploads on their way.
	StoragePath string
	// S3 is empty without BackendS3.
	S3 S3
	// MaxOrphans is how many orphan files one search may delete from the bucket; nil for the
	// limit of the service.
	MaxOrphans       *OrphanLimit
	MaxFileSize      int64
	StatementTimeout time.Duration
}

// S3 says where the bucket is and who reaches it.
type S3 struct {
	// Endpoint is the URL of the store, or empty for AWS.
	Endpoint string
	Region   string
	Bucket   string
	// Prefix starts the key of every file: empty, or a folder that ends with a slash.
	Prefix          string
	AccessKeyID     string
	SecretAccessKey string
}

// OrphanLimit is a number of files, or a share of those of the bucket.
type OrphanLimit struct {
	Files   int
	Percent int
}

// Port returns the port the service listens on. It needs no other setting, for the healthcheck
// command.
func Port(lookup func(string) (string, bool)) string {
	return valueOr(lookup, "PORT", "8004")
}

// Load reads the settings through lookup (os.LookupEnv in production) and reports every problem at once.
func Load(lookup func(string) (string, bool)) (Config, error) {
	var problems []error

	settings := Config{
		Port:             Port(lookup),
		DatabaseURL:      valueOr(lookup, "DATABASE_URL", ""),
		OwnerDatabaseURL: valueOr(lookup, "OWNER_DATABASE_URL", ""),
		GatewaySecret:    valueOr(lookup, "GATEWAY_SECRET", ""),
		Backend:          valueOr(lookup, "STORAGE_BACKEND", BackendDisk),
		StoragePath:      valueOr(lookup, "STORAGE_PATH", "/data"),
	}
	if settings.DatabaseURL == "" {
		problems = append(problems, errors.New("DATABASE_URL is required"))
	}
	if settings.OwnerDatabaseURL == "" {
		problems = append(problems, errors.New("OWNER_DATABASE_URL is required: the owner runs the migrations, and DATABASE_URL is now the login role requests run from"))
	}
	if len(settings.GatewaySecret) < gatewayauth.MinimumSecretBytes {
		problems = append(problems, fmt.Errorf("GATEWAY_SECRET must be at least %d bytes", gatewayauth.MinimumSecretBytes))
	}

	switch settings.Backend {
	case BackendDisk:
	case BackendS3:
		s3, s3Problems := loadS3(lookup)
		settings.S3 = s3
		problems = append(problems, s3Problems...)
		if text := valueOr(lookup, "S3_MAX_ORPHANS", ""); text != "" {
			limit, err := parseOrphanLimit(text)
			if err != nil {
				problems = append(problems, err)
			}
			settings.MaxOrphans = limit
		}
	default:
		problems = append(problems, errors.New("STORAGE_BACKEND must be disk or s3"))
	}

	maxFileSize, err := strconv.ParseInt(valueOr(lookup, "MAX_FILE_SIZE", strconv.Itoa(defaultMaxFileSize)), 10, 64)
	if err != nil || maxFileSize <= 0 {
		problems = append(problems, errors.New("MAX_FILE_SIZE must be a positive number of bytes"))
	}
	settings.MaxFileSize = maxFileSize

	statementTimeout, err := time.ParseDuration(valueOr(lookup, "STATEMENT_TIMEOUT", "10s"))
	if err != nil || statementTimeout < time.Millisecond {
		problems = append(problems, errors.New("STATEMENT_TIMEOUT must be a duration of at least 1ms, such as 10s"))
	}
	settings.StatementTimeout = statementTimeout

	if len(problems) > 0 {
		return Config{}, errors.Join(problems...)
	}
	return settings, nil
}

// loadS3 never quotes a value in a problem: a secret may have been pasted in the wrong variable.
func loadS3(lookup func(string) (string, bool)) (S3, []error) {
	settings := S3{
		Endpoint:        valueOr(lookup, "S3_ENDPOINT", ""),
		Region:          valueOr(lookup, "S3_REGION", ""),
		Bucket:          valueOr(lookup, "S3_BUCKET", ""),
		Prefix:          valueOr(lookup, "S3_PREFIX", ""),
		AccessKeyID:     valueOr(lookup, "S3_ACCESS_KEY_ID", ""),
		SecretAccessKey: valueOr(lookup, "S3_SECRET_ACCESS_KEY", ""),
	}
	var problems []error
	for _, required := range []struct{ name, value string }{
		{"S3_REGION", settings.Region},
		{"S3_BUCKET", settings.Bucket},
		{"S3_ACCESS_KEY_ID", settings.AccessKeyID},
		{"S3_SECRET_ACCESS_KEY", settings.SecretAccessKey},
	} {
		if required.value == "" {
			problems = append(problems, fmt.Errorf("%s is required when STORAGE_BACKEND is s3", required.name))
		}
	}
	if settings.Endpoint != "" && !isOrigin(settings.Endpoint) {
		problems = append(problems, errors.New("S3_ENDPOINT must be a URL such as https://s3.example.com, without credentials, path or query"))
	}
	if !prefixPattern.MatchString(settings.Prefix) {
		problems = append(problems, errors.New("S3_PREFIX must end with a slash and not start with one, such as baseveo/"))
	}
	return settings, problems
}

// parseOrphanLimit reads a number of files such as 50, or a share such as 2%.
func parseOrphanLimit(text string) (*OrphanLimit, error) {
	number, share := strings.CutSuffix(text, "%")
	// ParseUint takes no sign.
	value, err := strconv.ParseUint(number, 10, 31)
	if err != nil || (share && value > 100) {
		return nil, errors.New("S3_MAX_ORPHANS must be a number of files, such as 50, or a share of them from 0% to 100%")
	}
	if share {
		return &OrphanLimit{Percent: int(value)}, nil
	}
	return &OrphanLimit{Files: int(value)}, nil
}

// isOrigin tells whether text is an http or https URL with a host and nothing after it.
func isOrigin(text string) bool {
	address, err := url.Parse(text)
	if err != nil || address.Host == "" || (address.Scheme != "http" && address.Scheme != "https") {
		return false
	}
	return *address == url.URL{Scheme: address.Scheme, Host: address.Host} ||
		*address == url.URL{Scheme: address.Scheme, Host: address.Host, Path: "/"}
}

func valueOr(lookup func(string) (string, bool), name, fallback string) string {
	if value, found := lookup(name); found && value != "" {
		return value
	}
	return fallback
}
