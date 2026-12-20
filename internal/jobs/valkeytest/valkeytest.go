// Package valkeytest connects tests to a disposable Valkey as a user with the
// permissions agent-platform grants a manager.
package valkeytest

import (
	"context"
	"crypto/rand"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	valkey "github.com/valkey-io/valkey-go"
)

// managerCommands mirrors the command list of agent-platform's
// agent-platform.managerValkey, the only commands a manager's user may run.
var managerCommands = []string{
	"hello", "client|setinfo", "ping", "info", "get", "set", "del", "exists", "expire", "pexpire",
	"persist", "pttl", "incr", "scan", "sadd", "srem", "sismember", "smembers", "zadd", "zcard",
	"zrange", "zrem", "zremrangebyscore", "eval",
}

// Prefix returns a key prefix of its own for one test.
func Prefix() string { return "model-manager-test:" + rand.Text() + ":" }

// Client connects to VALKEY_TEST_ADDR as a new user limited to prefix and the
// manager commands, and skips the test when the variable is unset.
func Client(t *testing.T, prefix string) valkey.Client {
	t.Helper()
	address := os.Getenv("VALKEY_TEST_ADDR")
	if address == "" {
		t.Skip("VALKEY_TEST_ADDR is unset")
	}
	admin, err := valkey.NewClient(valkey.ClientOption{InitAddress: []string{address}, DisableCache: true})
	require.NoError(t, err)
	defer admin.Close()
	user, password := "test-"+strings.ToLower(rand.Text()), rand.Text()
	rules := []string{"on", ">" + password, "resetchannels", "-@all", "~" + prefix + "*"}
	for _, command := range managerCommands {
		rules = append(rules, "+"+command)
	}
	require.NoError(t, admin.Do(t.Context(), admin.B().AclSetuser().Username(user).Rule(rules...).Build()).Error())
	t.Cleanup(func() {
		cleanup, err := valkey.NewClient(valkey.ClientOption{InitAddress: []string{address}, DisableCache: true})
		if err != nil {
			return
		}
		defer cleanup.Close()
		_ = cleanup.Do(context.Background(), cleanup.B().AclDeluser().Username(user).Build()).Error()
	})
	client, err := valkey.NewClient(valkey.ClientOption{InitAddress: []string{address}, Username: user, Password: password, DisableCache: true})
	require.NoError(t, err)
	t.Cleanup(client.Close)
	return client
}
