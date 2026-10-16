package main

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	clientv3 "go.etcd.io/etcd/client/v3"
)

// TestHelpListsAllSubcommands pins the top-level help contract: the help
// command succeeds and its usage on stdout names every subcommand.
func TestHelpListsAllSubcommands(t *testing.T) {
	application := newTestApplication(t)
	exitCode := application.run(context.Background(), []string{"help"})
	require.Equal(t, 0, exitCode)
	for _, name := range []string{"validate", "render", "publish", "rollback"} {
		require.Contains(t, outputString(t, application.stdout), name)
	}
}

// TestHttpsEndpointPolicy pins the production endpoint policy: only https://
// endpoints pass. This is the single enforcement point of the internal-mTLS
// etcd rule, so relaxing it would otherwise let ETCD_USERNAME/ETCD_PASSWORD
// leave the machine over a plaintext connection without any test turning
// red.
func TestHttpsEndpointPolicy(t *testing.T) {
	cases := []struct {
		name     string
		endpoint string
		accepted bool
	}{
		{"https endpoint accepted", "https://etcd-1.internal:2379", true},
		{"http endpoint rejected", "http://etcd-1.internal:2379", false},
		{"schemeless endpoint rejected", "etcd-1.internal:2379", false},
		{"empty endpoint rejected", "", false},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			err := httpsEndpoint(testCase.endpoint)
			if testCase.accepted {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
		})
	}
}

func TestValidateDoesNotConstructEtcdClient(t *testing.T) {
	application := newTestApplication(t)
	application.newEtcdClient = func(etcdOptions) (*clientv3.Client, error) {
		t.Fatal("validate must not connect to etcd")
		return nil, nil
	}
	exitCode := application.run(context.Background(), []string{
		"validate", "--root", fixtureRoot(t), "--env", "prod", "--cluster", "china", "--company", "acme", "--project", "account",
	})
	require.Equal(t, 0, exitCode)
}

func TestRenderPrintsOnlyRedactedConfiguration(t *testing.T) {
	application := newTestApplication(t)
	exitCode := application.run(context.Background(), []string{
		"render", "--root", fixtureRoot(t), "--env", "prod", "--cluster", "china", "--company", "acme", "--project", "account",
		"--service", "user", "--color", "blue", "--namespace", "application",
	})
	require.Equal(t, 0, exitCode)
	require.Contains(t, outputString(t, application.stdout), "<redacted>")
	require.NotContains(t, outputString(t, application.stdout), "actual-secret")
	require.NotContains(t, outputString(t, application.stderr), "actual-secret")
}

func TestPublishThenRollbackChangesWhatRuntimeClientLoads(t *testing.T) {
	application, endpoints := newPublishingTestApplication(t)
	root := publishingFixtureRoot(t, "one")
	require.Equal(t, 0, application.run(context.Background(), publishArgs(root, endpoints, releaseOne)))
	runtime := newRuntimeClient(t, endpoints, "user", "blue", "application")
	require.NoError(t, runtime.Load())
	require.Equal(t, "one", runtime.GetString("version"))
	writePublishedVersion(t, root, "two")
	require.Equal(t, 0, application.run(context.Background(), publishArgs(root, endpoints, releaseTwo)))
	require.Eventually(t, func() bool { return runtime.GetString("version") == "two" }, 5*time.Second, 20*time.Millisecond)
	require.Equal(t, 0, application.run(context.Background(), rollbackArgs(endpoints, releaseOne)))
	require.Eventually(t, func() bool { return runtime.GetString("version") == "one" }, 5*time.Second, 20*time.Millisecond)
}

// TestPublishPrintsOnlyConfigurationIdentifiers pins the output contract of
// publish: the project identity and release id only, never configuration
// values such as the decrypted secret or any rendered document content.
func TestPublishPrintsOnlyConfigurationIdentifiers(t *testing.T) {
	application, endpoints := newPublishingTestApplication(t)
	root := publishingFixtureRoot(t, "one")
	require.Equal(t, 0, application.run(context.Background(), publishArgs(root, endpoints, releaseOne)))
	require.Contains(t, outputString(t, application.stdout), releaseOne)
	require.Contains(t, outputString(t, application.stdout), "prod/china/acme/account")
	require.NotContains(t, outputString(t, application.stdout), "actual-secret")
	require.NotContains(t, outputString(t, application.stderr), "actual-secret")
	require.NotContains(t, outputString(t, application.stdout), "8081")
}

// TestUsageErrorsExitWithCodeTwo pins the exit code of usage failures: a
// missing command, an unknown command and a malformed release id all fail
// with exit code 2 without ever constructing an etcd client.
func TestUsageErrorsExitWithCodeTwo(t *testing.T) {
	application := newTestApplication(t)
	require.Equal(t, 2, application.run(context.Background(), nil))
	require.Equal(t, 2, application.run(context.Background(), []string{"explode"}))
	require.Equal(t, 2, application.run(context.Background(), []string{
		"publish", "--root", fixtureRoot(t), "--env", "prod", "--cluster", "china",
		"--company", "acme", "--project", "account", "--endpoints", "https://etcd.example:2379",
		"--release-id", "not-a-git-id",
	}))
}
