package config_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/baseveo/baseveo-storage/internal/config"
)

const gatewaySecret = "a-gateway-secret-of-at-least-32-bytes"

func lookupIn(values map[string]string) func(string) (string, bool) {
	return func(name string) (string, bool) {
		value, found := values[name]
		return value, found
	}
}

func TestLoadAppliesDefaults(t *testing.T) {
	lookup := lookupIn(map[string]string{
		"DATABASE_URL": "postgres://authenticator@localhost/baseveo", "OWNER_DATABASE_URL": "postgres://owner@localhost/baseveo", "GATEWAY_SECRET": gatewaySecret,
	})

	settings, err := config.Load(lookup)

	require.NoError(t, err)
	assert.Equal(t, config.Config{
		Port:             "8004",
		DatabaseURL:      "postgres://authenticator@localhost/baseveo",
		OwnerDatabaseURL: "postgres://owner@localhost/baseveo",
		GatewaySecret:    gatewaySecret,
		Backend:          config.BackendDisk,
		StoragePath:      "/data",
		MaxFileSize:      50 << 20,
		StatementTimeout: 10 * time.Second,
	}, settings)
}

func TestLoadReportsEveryProblem(t *testing.T) {
	lookup := lookupIn(map[string]string{"MAX_FILE_SIZE": "-1", "STATEMENT_TIMEOUT": "soon"})

	_, err := config.Load(lookup)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "DATABASE_URL is required")
	assert.Contains(t, err.Error(), "OWNER_DATABASE_URL is required")
	assert.Contains(t, err.Error(), "GATEWAY_SECRET")
	assert.Contains(t, err.Error(), "MAX_FILE_SIZE")
	assert.Contains(t, err.Error(), "STATEMENT_TIMEOUT")
}

func s3Values(changes map[string]string) map[string]string {
	values := map[string]string{
		"DATABASE_URL": "postgres://authenticator@localhost/baseveo", "OWNER_DATABASE_URL": "postgres://owner@localhost/baseveo", "GATEWAY_SECRET": gatewaySecret,
		"STORAGE_BACKEND": "s3", "S3_ENDPOINT": "https://s3.example.com", "S3_REGION": "auto", "S3_BUCKET": "files",
		"S3_PREFIX": "projects/one/", "S3_ACCESS_KEY_ID": "test-key", "S3_SECRET_ACCESS_KEY": "test-value",
	}
	for name, value := range changes {
		values[name] = value
	}
	return values
}

func TestLoadReadsTheRemoteStore(t *testing.T) {
	settings, err := config.Load(lookupIn(s3Values(nil)))

	require.NoError(t, err)
	assert.Equal(t, config.BackendS3, settings.Backend)
	assert.Equal(t, config.S3{
		Endpoint: "https://s3.example.com", Region: "auto", Bucket: "files", Prefix: "projects/one/",
		AccessKeyID: "test-key", SecretAccessKey: "test-value",
	}, settings.S3)
	assert.Nil(t, settings.MaxOrphans)
}

func TestLoadReadsTheOrphansToDelete(t *testing.T) {
	for value, want := range map[string]config.OrphanLimit{
		"0": {}, "1234": {Files: 1234}, "0%": {}, "2%": {Percent: 2}, "100%": {Percent: 100},
	} {
		t.Run(value, func(t *testing.T) {
			settings, err := config.Load(lookupIn(s3Values(map[string]string{"S3_MAX_ORPHANS": value})))

			require.NoError(t, err)
			assert.Equal(t, &want, settings.MaxOrphans)
		})
	}
}

func TestLoadAcceptsTheOptionalSettingsOfTheRemoteStoreEmpty(t *testing.T) {
	_, err := config.Load(lookupIn(s3Values(map[string]string{"S3_ENDPOINT": "", "S3_PREFIX": ""})))

	require.NoError(t, err)
}

func TestLoadRefusesARemoteStoreItCannotUseWithoutQuotingIt(t *testing.T) {
	tests := []struct{ name, variable, value string }{
		{name: "unknown backend", variable: "STORAGE_BACKEND", value: "misplaced"},
		{name: "no region", variable: "S3_REGION"},
		{name: "no bucket", variable: "S3_BUCKET"},
		{name: "no key", variable: "S3_ACCESS_KEY_ID"},
		{name: "no secret", variable: "S3_SECRET_ACCESS_KEY"},
		{name: "endpoint without scheme", variable: "S3_ENDPOINT", value: "misplaced"},
		{name: "endpoint with another scheme", variable: "S3_ENDPOINT", value: "ftp://misplaced"},
		{name: "endpoint with credentials", variable: "S3_ENDPOINT", value: "https://misplaced@s3.example.com"},
		{name: "endpoint with a bucket", variable: "S3_ENDPOINT", value: "https://s3.example.com/misplaced"},
		{name: "endpoint with a query", variable: "S3_ENDPOINT", value: "https://s3.example.com?misplaced"},
		{name: "prefix without its last slash", variable: "S3_PREFIX", value: "misplaced"},
		{name: "orphans that are not a number", variable: "S3_MAX_ORPHANS", value: "misplaced"},
		{name: "negative orphans", variable: "S3_MAX_ORPHANS", value: "-1"},
		{name: "more than every file", variable: "S3_MAX_ORPHANS", value: "101%"},
		{name: "prefix with a first slash", variable: "S3_PREFIX", value: "/misplaced/"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := config.Load(lookupIn(s3Values(map[string]string{test.variable: test.value})))

			require.ErrorContains(t, err, test.variable)
			assert.NotContains(t, err.Error(), "misplaced")
		})
	}
}
