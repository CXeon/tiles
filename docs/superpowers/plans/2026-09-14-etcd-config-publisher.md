# etcd Configuration Compiler and Publisher Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Build `configctl`, a deterministic directory-scanning compiler and publisher that decrypts SOPS fragments in memory, renders complete effective configurations, validates optional JSON Schemas, writes immutable etcd releases, and atomically activates or rolls them back.

**Architecture:** `internal/configcompiler` owns filesystem discovery, YAML normalization, inheritance merging, secret-path tracking, schema validation, and redacted rendering. `internal/configpublisher` owns immutable etcd writes, release manifest verification, compare-and-swap activation, and rollback. `cmd/configctl` is a thin standard-library CLI over those packages and can run locally or unchanged inside a future CI pipeline.

**Tech Stack:** Go 1.25.5, etcd client/server v3.6.7, `github.com/goccy/go-yaml` v1.19.2, `github.com/santhosh-tekuri/jsonschema/v6` v6.0.3, external `sops` CLI, `github.com/stretchr/testify`.

**Spec:** `docs/superpowers/specs/2026-09-14-etcd-config-center-design.md`

## Global Constraints

- Execute `docs/superpowers/plans/2026-09-14-etcd-config-runtime-client.md` Task 1 first; this plan consumes `internal/configdist` without redefining release keys or manifest types.
- The centralized Git repository is the only source of configuration. Directory structure declares services, colors, and namespaces; there is no project manifest.
- Merge order is project `clear`, service `clear`, then service color. There is no project-level non-clear color.
- Maps merge recursively; scalars and arrays replace lower layers; cross-layer type changes fail; inherited keys cannot be deleted.
- Every service requires `clear/application.yaml`; an empty `{}` source file may declare a service or color with no differences.
- Secret files are named `<namespace>.secrets.sops.yaml`, are decrypted only in memory, and may not duplicate a leaf key from the same layer's plain file.
- One publish compiles the whole project into a single immutable Git-SHA release and changes only the project `active` key after all payloads and the manifest verify.
- `validate` never contacts etcd; `render` always redacts secret-derived values; `publish` and errors never print effective payloads.
- The exact CI platform, external secret manager, release retention, and management UI are outside this plan.

---

### Task 1: Directory scanner and source declaration model

**Files:**
- Create: `internal/configcompiler/model.go`
- Create: `internal/configcompiler/scanner.go`
- Create: `internal/configcompiler/scanner_test.go`

**Interfaces:**
- Consumes: `configdist.ProjectScope`.
- Produces: `configcompiler.SourceProject`, `SourceService`, `SourceLayer`, `Target`, `Scan`, and `SourceProject.Targets`.

Create these test-only helpers at the top of `scanner_test.go`:

```go
func writeProjectTree(t *testing.T, files map[string]string) string
func testProjectScope() configdist.ProjectScope
```

`writeProjectTree` creates a unique root under `t.TempDir()`, creates only the parent directories named by the fixture, writes each file with mode `0600`, and rejects absolute or parent-traversing fixture paths. `testProjectScope` returns the `prod/china/acme/account` scope used throughout compiler tests.

- [ ] **Step 1: Write failing valid-tree and discovery tests**

```go
func TestScanDiscoversServicesColorsAndNamespaceUnion(t *testing.T) {
	root := writeProjectTree(t, map[string]string{
		"_project/clear/application.yaml":  "log:\n  level: info\n",
		"_project/clear/feature-flags.yaml": "feature:\n  shared: true\n",
		"user/clear/application.yaml":      "server:\n  port: 8081\n",
		"user/blue/feature-flags.yaml":     "feature:\n  newProfile: true\n",
		"file/clear/application.yaml":      "{}\n",
	})
	project, err := Scan(root, configdist.ProjectScope{Env: "prod", Cluster: "china", Company: "acme", Project: "account"})
	require.NoError(t, err)
	require.Equal(t, []Target{
		{Service: "file", Color: "clear", Namespace: "application"},
		{Service: "file", Color: "clear", Namespace: "feature-flags"},
		{Service: "user", Color: "blue", Namespace: "application"},
		{Service: "user", Color: "blue", Namespace: "feature-flags"},
		{Service: "user", Color: "clear", Namespace: "application"},
		{Service: "user", Color: "clear", Namespace: "feature-flags"},
	}, project.Targets())
}

func TestScanAcceptsEmptyApplicationAsColorMarker(t *testing.T) {
	root := writeProjectTree(t, map[string]string{
		"user/clear/application.yaml": "{}\n",
		"user/blue/application.yaml":  "{}\n",
	})
	project, err := Scan(root, testProjectScope())
	require.NoError(t, err)
	require.Contains(t, project.Targets(), Target{Service: "user", Color: "blue", Namespace: "application"})
}
```

- [ ] **Step 2: Write failing rejection tests**

```go
func TestScanRejectsMissingClearApplication(t *testing.T)
func TestScanRejectsProjectBlueDirectory(t *testing.T)
func TestScanRejectsUnknownFilesAndSymlinks(t *testing.T)
func TestScanRejectsSchemaOutsideServiceClear(t *testing.T)
func TestScanRejectsSecretFileWithoutMatchingNamespaceName(t *testing.T)
```

Each test creates exactly one invalid tree and asserts `errors.Is(err, ErrInvalidSourceTree)` plus the offending relative path in the error.

- [ ] **Step 3: Run scanner tests and verify failure**

Run: `go test ./internal/configcompiler -run 'TestScan' -v`

Expected: FAIL because the package and scanner do not exist.

- [ ] **Step 4: Implement the source model**

```go
var ErrInvalidSourceTree = errors.New("invalid configuration source tree")

type Target struct {
	Service   string
	Color     string
	Namespace string
}

type SourceLayer struct {
	PlainPath  string
	SecretPath string
}

type SourceService struct {
	Colors  map[string]map[string]SourceLayer
	Schemas map[string]string
}

type SourceProject struct {
	Root         string
	Scope        configdist.ProjectScope
	ProjectClear map[string]SourceLayer
	Services     map[string]SourceService
}

func Scan(root string, scope configdist.ProjectScope) (*SourceProject, error)
func (p *SourceProject) Targets() []Target
func (p *SourceProject) Layers(target Target) []SourceLayer
```

Use `os.ReadDir` and `DirEntry.Type`; reject symlinks at every scanned level. Accept only service/color/namespace segments matching `^[A-Za-z0-9][A-Za-z0-9._-]*$`, reserve `_project`, parse `.secrets.sops.yaml` before the generic `.yaml` suffix, recognize only those two YAML forms plus service-clear `.schema.json` sidecars, require each service's plain `clear/application.yaml`, and return targets sorted by service, color, namespace.

- [ ] **Step 5: Run scanner tests**

Run: `go test ./internal/configcompiler -run 'TestScan' -v`

Expected: PASS.

- [ ] **Step 6: Commit source discovery**

```bash
git add internal/configcompiler/model.go internal/configcompiler/scanner.go internal/configcompiler/scanner_test.go
git commit -m "feat(config): discover configuration source tree"
```

---

### Task 2: YAML loading, inheritance merge, and compiled payloads

**Files:**
- Create: `internal/configcompiler/loader.go`
- Create: `internal/configcompiler/merge.go`
- Create: `internal/configcompiler/compiler.go`
- Create: `internal/configcompiler/compiler_test.go`
- Modify: `go.mod`
- Modify: `go.sum`

**Interfaces:**
- Consumes: `SourceProject.Targets`, `SourceProject.Layers`, `configdist.Encode`, `configdist.Checksum`.
- Produces: `Decryptor`, `Document`, `EffectiveConfig`, `CompiledProject`, `Compile`.

Create the shared compiler-test helpers in `compiler_test.go`:

```go
type rejectSecrets struct{}

func (rejectSecrets) Decrypt(context.Context, string) ([]byte, error)

type staticDecryptor struct {
	content []byte
}

func (d staticDecryptor) Decrypt(context.Context, string) ([]byte, error)
func scanFixture(t *testing.T, files map[string]string) *SourceProject
```

`rejectSecrets.Decrypt` returns a fixed test error, `staticDecryptor.Decrypt` returns a clone of its content, and `scanFixture` composes `writeProjectTree`, `testProjectScope`, and `Scan`, failing the test immediately on scan errors.

- [ ] **Step 1: Write failing merge and compile tests**

```go
func TestCompileMergesMapsAndReplacesScalarsAndArrays(t *testing.T) {
	project := scanFixture(t, map[string]string{
		"_project/clear/application.yaml": "http:\n  timeout: 3s\n  origins: [admin, web]\nlog:\n  level: info\n",
		"user/clear/application.yaml":     "http:\n  timeout: 5s\n  origins: [user]\n",
		"user/blue/application.yaml":      "feature:\n  newProfile: true\n",
	})
	compiled, err := Compile(context.Background(), project, rejectSecrets{})
	require.NoError(t, err)
	userBlue, ok := compiled.Config(Target{Service: "user", Color: "blue", Namespace: "application"})
	require.True(t, ok)
	require.JSONEq(t, `{"feature":{"newProfile":true},"http":{"origins":["user"],"timeout":"5s"},"log":{"level":"info"}}`, string(userBlue.Payload))
}

func TestCompileRejectsCrossLayerTypeChange(t *testing.T) {
	project := scanFixture(t, map[string]string{
		"_project/clear/application.yaml": "http:\n  timeout: 3s\n",
		"user/clear/application.yaml":     "http: disabled\n",
	})
	_, err := Compile(context.Background(), project, rejectSecrets{})
	require.ErrorIs(t, err, ErrTypeConflict)
}

func TestCompileRejectsPlainSecretLeafCollisionInOneLayer(t *testing.T) {
	project := scanFixture(t, map[string]string{
		"user/clear/application.yaml":              "database:\n  password: plain\n",
		"user/clear/application.secrets.sops.yaml": "encrypted fixture",
	})
	decryptor := staticDecryptor{content: []byte("database:\n  password: secret\n")}
	_, err := Compile(context.Background(), project, decryptor)
	require.ErrorIs(t, err, ErrSecretCollision)
}

func TestCompileInvalidSecretYAMLDoesNotLeakDecryptedContent(t *testing.T) {
	project := scanFixture(t, map[string]string{
		"user/clear/application.yaml":              "{}\n",
		"user/clear/application.secrets.sops.yaml": "encrypted fixture",
	})
	decryptor := staticDecryptor{content: []byte("password: actual-secret\nbroken: [")}
	_, err := Compile(context.Background(), project, decryptor)
	require.ErrorIs(t, err, ErrInvalidYAML)
	require.NotContains(t, err.Error(), "actual-secret")
}
```

- [ ] **Step 2: Run compiler tests and verify failure**

Run: `go test ./internal/configcompiler -run 'TestCompile' -v`

Expected: FAIL because loading and compilation do not exist.

- [ ] **Step 3: Define exact compilation interfaces**

```go
var (
	ErrInvalidYAML    = errors.New("invalid configuration yaml")
	ErrTypeConflict  = errors.New("configuration type conflict")
	ErrSecretCollision = errors.New("plain and secret configuration collision")
)

type Decryptor interface {
	Decrypt(ctx context.Context, path string) ([]byte, error)
}

type Document struct {
	Data           map[string]any
	SensitivePaths map[string]struct{}
}

type EffectiveConfig struct {
	Target         Target
	Data           map[string]any
	Payload        []byte
	SHA256         string
	SensitivePaths map[string]struct{}
}

type CompiledProject struct {
	Scope   configdist.ProjectScope
	Configs []EffectiveConfig
}

func Compile(ctx context.Context, source *SourceProject, decryptor Decryptor) (*CompiledProject, error)
func (p *CompiledProject) Config(target Target) (EffectiveConfig, bool)
```

Sensitive paths use RFC 6901 JSON pointers, not dotted strings, so keys cannot make redaction ambiguous.

- [ ] **Step 4: Implement YAML normalization and merge rules**

Read plain files with `os.ReadFile`; decrypt secret files only through `Decryptor`. Decode using `github.com/goccy/go-yaml` into `map[string]any`, normalize nested mappings to `map[string]any`, reject non-object roots and duplicate YAML keys, and retain `nil` as a value rather than interpreting it as deletion. Do not wrap raw parser errors because they may embed source lines; return the fixed error class plus file path and only safely extracted line/column metadata.

Implement:

```go
func loadPlain(path string) (Document, error)
func loadSecret(ctx context.Context, path string, decryptor Decryptor) (Document, error)
func mergeDisjoint(plain, secret Document) (Document, error)
func overlay(base, higher Document) (Document, error)
func collectLeafPointers(value map[string]any) map[string]struct{}
```

`mergeDisjoint` rejects duplicate leaf pointers. `overlay` recursively merges map/map, fully replaces scalar/scalar and slice/slice, and returns `ErrTypeConflict` for map/scalar, scalar/map, slice/scalar, or scalar/slice changes. Deep-clone all inserted maps and slices so compiled targets do not share mutable collections.

- [ ] **Step 5: Build deterministic payloads and checksums**

For every sorted target, load project clear, service clear, and service color layers in order; union sensitive paths conservatively across all contributing secret documents; encode with `configdist.Encode`; and fill SHA-256 using `configdist.Checksum`. A color equal to `clear` must not apply the service-clear layer twice.

- [ ] **Step 6: Run compiler tests and dependency cleanup**

Run: `go test ./internal/configcompiler -run 'TestCompile' -v`

Expected: PASS.

Run: `go mod tidy`

Expected: `github.com/goccy/go-yaml v1.19.2` moves to the direct requirement block because it is already present at that version.

- [ ] **Step 7: Commit deterministic compilation**

```bash
git add internal/configcompiler go.mod go.sum
git commit -m "feat(config): compile effective configuration payloads"
```

---

### Task 3: SOPS command decryptor

**Files:**
- Create: `internal/configcompiler/sops.go`
- Create: `internal/configcompiler/sops_test.go`

**Interfaces:**
- Consumes: `Decryptor`.
- Produces: `SOPSDecryptor`, which satisfies `Decryptor`.

- [ ] **Step 1: Write failing command-construction and redaction tests**

```go
func TestSOPSDecryptorReturnsStdoutWithoutWritingItToErrors(t *testing.T) {
	decryptor := SOPSDecryptor{Binary: helperSOPSBinary(t)}
	payload, err := decryptor.Decrypt(context.Background(), "/repo/user/clear/application.secrets.sops.yaml")
	require.NoError(t, err)
	require.Equal(t, "database:\n  password: actual-secret\n", string(payload))
}

func TestSOPSDecryptorErrorDoesNotContainPlaintext(t *testing.T) {
	decryptor := SOPSDecryptor{Binary: failingHelperSOPSBinary(t, "actual-secret")}
	_, err := decryptor.Decrypt(context.Background(), "/repo/user/clear/application.secrets.sops.yaml")
	require.Error(t, err)
	require.NotContains(t, err.Error(), "actual-secret")
}
```

Use the standard Go helper-process pattern so the test does not require a locally installed SOPS binary.

Define both helpers in `sops_test.go`:

```go
func helperSOPSBinary(t *testing.T) string
func failingHelperSOPSBinary(t *testing.T, forbidden string) string
func TestSOPSHelperProcess(t *testing.T)
```

Each helper sets a test marker with `t.Setenv`, writes an executable wrapper under `t.TempDir()` that invokes `os.Args[0] -test.run=^TestSOPSHelperProcess$ -- "$@"`, and returns the wrapper path. `TestSOPSHelperProcess` returns normally unless the marker is set; in helper mode it asserts the exact `decrypt --input-type yaml --output-type yaml <path>` arguments after `--`, then writes either fixture plaintext to stdout and exits zero or the forbidden value to stderr and exits nonzero. The production error must expose neither stream.

- [ ] **Step 2: Run SOPS tests and verify failure**

Run: `go test ./internal/configcompiler -run 'TestSOPSDecryptor' -v`

Expected: FAIL because `SOPSDecryptor` does not exist.

- [ ] **Step 3: Implement in-memory SOPS decryption**

```go
type SOPSDecryptor struct {
	Binary string
}

func (d SOPSDecryptor) Decrypt(ctx context.Context, path string) ([]byte, error) {
	binary := d.Binary
	if binary == "" {
		binary = "sops"
	}
	command := exec.CommandContext(ctx, binary, "decrypt", "--input-type", "yaml", "--output-type", "yaml", path)
	var stdout bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = io.Discard
	if err := command.Run(); err != nil {
		return nil, fmt.Errorf("decrypt sops file %q: %w", path, err)
	}
	if stdout.Len() == 0 {
		return nil, fmt.Errorf("decrypt sops file %q: empty output", path)
	}
	return bytes.Clone(stdout.Bytes()), nil
}
```

Do not include stdout or stderr in returned errors. Preserve the caller environment so `SOPS_AGE_KEY`, `SOPS_AGE_KEY_FILE`, or future KMS credentials work without package-specific handling.

- [ ] **Step 4: Run SOPS and compiler tests**

Run: `go test ./internal/configcompiler -run 'TestSOPSDecryptor|TestCompile' -v`

Expected: PASS.

- [ ] **Step 5: Commit SOPS integration**

```bash
git add internal/configcompiler/sops.go internal/configcompiler/sops_test.go
git commit -m "feat(config): decrypt SOPS source fragments"
```

---

### Task 4: Optional per-service JSON Schema validation

**Files:**
- Modify: `internal/configcompiler/scanner.go`
- Create: `internal/configcompiler/schema.go`
- Create: `internal/configcompiler/schema_test.go`
- Modify: `go.mod`
- Modify: `go.sum`

**Interfaces:**
- Consumes: `SourceService.Schemas`, `CompiledProject.Configs`.
- Produces: `ValidateSchemas`.

- [ ] **Step 1: Add the schema dependency at the reviewed version**

Run: `go get github.com/santhosh-tekuri/jsonschema/v6@v6.0.3`

Expected: `go.mod` adds the v6 module as a direct requirement.

- [ ] **Step 2: Write failing optional-schema tests**

Schema convention is `service/clear/<namespace>.schema.json`; it validates the final effective document for every color of that service and namespace.

```go
func TestValidateSchemasChecksEveryColor(t *testing.T) {
	project := scanFixture(t, map[string]string{
		"user/clear/application.yaml": "server:\n  port: 8081\n",
		"user/blue/application.yaml":  "server:\n  port: 0\n",
		"user/clear/application.schema.json": `{
		  "$schema":"https://json-schema.org/draft/2020-12/schema",
		  "type":"object",
		  "properties":{"server":{"type":"object","properties":{"port":{"type":"integer","minimum":1}},"required":["port"]}},
		  "required":["server"]
		}`,
	})
	compiled, err := Compile(context.Background(), project, rejectSecrets{})
	require.NoError(t, err)
	err = ValidateSchemas(project, compiled)
	require.ErrorIs(t, err, ErrSchemaValidation)
	require.Contains(t, err.Error(), "user/blue/application")
}

func TestValidateSchemasAllowsMissingOptionalSchema(t *testing.T) {
	project := scanFixture(t, map[string]string{"user/clear/application.yaml": "server:\n  port: 8081\n"})
	compiled, err := Compile(context.Background(), project, rejectSecrets{})
	require.NoError(t, err)
	require.NoError(t, ValidateSchemas(project, compiled))
}

func TestValidateSchemasErrorDoesNotLeakInstanceValue(t *testing.T) {
	project := scanFixture(t, map[string]string{
		"user/clear/application.yaml":             "token: actual-secret\n",
		"user/clear/application.schema.json": `{"type":"object","properties":{"token":{"type":"integer"}}}`,
	})
	compiled, err := Compile(context.Background(), project, rejectSecrets{})
	require.NoError(t, err)
	err = ValidateSchemas(project, compiled)
	require.ErrorIs(t, err, ErrSchemaValidation)
	require.NotContains(t, err.Error(), "actual-secret")
}
```

- [ ] **Step 3: Run schema tests and verify failure**

Run: `go test ./internal/configcompiler -run 'TestValidateSchemas' -v`

Expected: FAIL because schema validation does not exist.

- [ ] **Step 4: Implement offline file-only schema validation**

```go
var ErrSchemaValidation = errors.New("configuration schema validation failed")

func ValidateSchemas(source *SourceProject, compiled *CompiledProject) error
```

Compile each sidecar with `jsonschema.NewCompiler()` and `Compiler.Compile(fileURL)`, validate the corresponding `EffectiveConfig.Data` with `Schema.Validate`, and report only target identity plus schema/instance locations and failed keyword. Never wrap or print a raw validation error because it may include the instance value. Allow the standard `$schema` dialect identifier, but reject non-local HTTP/HTTPS `$ref` values so validation is deterministic and works offline; local `$ref` files must remain within the project root after `filepath.EvalSymlinks` and `filepath.Rel` checks.

- [ ] **Step 5: Run schema and compiler tests**

Run: `go test ./internal/configcompiler -run 'TestValidateSchemas|TestCompile' -v`

Expected: PASS.

Run: `go mod tidy`

Expected: dependency files are stable and contain `github.com/santhosh-tekuri/jsonschema/v6 v6.0.3`.

- [ ] **Step 6: Commit schema support**

```bash
git add internal/configcompiler/scanner.go internal/configcompiler/schema.go internal/configcompiler/schema_test.go go.mod go.sum
git commit -m "feat(config): validate effective config schemas"
```

---

### Task 5: Redacted human rendering

**Files:**
- Create: `internal/configcompiler/render.go`
- Create: `internal/configcompiler/render_test.go`

**Interfaces:**
- Consumes: `EffectiveConfig.Data`, `EffectiveConfig.SensitivePaths`.
- Produces: `RenderRedactedYAML`.

- [ ] **Step 1: Write failing redaction tests**

```go
func TestRenderRedactedYAMLNeverShowsSecretValues(t *testing.T) {
	effective := EffectiveConfig{
		Target: Target{Service: "user", Color: "clear", Namespace: "application"},
		Data: map[string]any{
			"database": map[string]any{"host": "mysql.internal", "password": "actual-secret"},
		},
		SensitivePaths: map[string]struct{}{`/database/password`: {}},
	}
	rendered, err := RenderRedactedYAML(effective)
	require.NoError(t, err)
	require.Contains(t, string(rendered), "host: mysql.internal")
	require.Contains(t, string(rendered), "password: <redacted>")
	require.NotContains(t, string(rendered), "actual-secret")
	require.Equal(t, "actual-secret", effective.Data["database"].(map[string]any)["password"])
}
```

- [ ] **Step 2: Run render tests and verify failure**

Run: `go test ./internal/configcompiler -run 'TestRenderRedactedYAML' -v`

Expected: FAIL because rendering does not exist.

- [ ] **Step 3: Implement clone-first redaction**

```go
func RenderRedactedYAML(effective EffectiveConfig) ([]byte, error)
func redactPointer(root map[string]any, pointer string) error
```

Deep-clone the data, replace every sensitive leaf with the literal `<redacted>`, sort keys through a deterministic intermediate JSON round trip, then encode YAML. Missing or malformed sensitive pointers are errors because silently leaving a secret visible is unsafe. Do not add an unredacted rendering API or CLI switch.

- [ ] **Step 4: Run render and compiler tests**

Run: `go test ./internal/configcompiler -run 'TestRenderRedactedYAML|TestCompile' -v`

Expected: PASS.

- [ ] **Step 5: Commit redacted rendering**

```bash
git add internal/configcompiler/render.go internal/configcompiler/render_test.go
git commit -m "feat(config): render redacted effective configs"
```

---

### Task 6: Immutable release publication and rollback

**Files:**
- Create: `internal/configpublisher/publisher.go`
- Create: `internal/configpublisher/publisher_test.go`
- Create: `internal/configpublisher/testutil_test.go`

**Interfaces:**
- Consumes: `configcompiler.CompiledProject`, `configdist.Manifest`, key builders, deterministic encoding, and checksums.
- Produces: `configpublisher.Publisher`, `Publisher.Publish`, `Publisher.Rollback`, `ErrReleaseConflict`, `ErrConcurrentPublish`, `ErrInvalidExistingRelease`.

Create `testutil_test.go` with these exact fixture helpers:

```go
const (
	releaseOne = "1111111111111111111111111111111111111111"
	releaseTwo = "2222222222222222222222222222222222222222"
)

func newEmbeddedEtcdClient(t *testing.T) *clientv3.Client
func compiledProjectFixture(t *testing.T) *configcompiler.CompiledProject
func getValue(t *testing.T, client *clientv3.Client, key string) string
func activeKey(t *testing.T, scope configdist.ProjectScope) string
func configKey(t *testing.T, scope configdist.ProjectScope, releaseID string, entry configdist.ManifestEntry) string
func getManifest(t *testing.T, client *clientv3.Client, scope configdist.ProjectScope, releaseID string) configdist.Manifest
func activateFixture(t *testing.T, client *clientv3.Client, scope configdist.ProjectScope, releaseID string)
```

Reuse the isolated embedded-etcd pattern from `registry/etcd/testutil_test.go`. `compiledProjectFixture` returns two deterministic targets with matching payload checksums; getters require exactly one key/value and decode through `configdist`; `activateFixture` writes only the explicitly provided scope's active key.

- [ ] **Step 1: Write failing complete-publish tests with embedded etcd**

```go
func TestPublishWritesCompleteReleaseBeforeActivating(t *testing.T) {
	client := newEmbeddedEtcdClient(t)
	publisher := New(client)
	compiled := compiledProjectFixture(t)
	require.NoError(t, publisher.Publish(context.Background(), compiled, releaseOne, time.Unix(100, 0)))
	require.Equal(t, releaseOne, getValue(t, client, activeKey(t, compiled.Scope)))
	manifest := getManifest(t, client, compiled.Scope, releaseOne)
	require.Len(t, manifest.Entries, len(compiled.Configs))
	for _, entry := range manifest.Entries {
		payload := getValue(t, client, configKey(t, compiled.Scope, releaseOne, entry))
		require.Equal(t, entry.SHA256, configdist.Checksum([]byte(payload)))
	}
}

func TestPublishFailureLeavesActiveUnchanged(t *testing.T) {
	client := newEmbeddedEtcdClient(t)
	publisher := New(client)
	compiled := compiledProjectFixture(t)
	activateFixture(t, client, compiled.Scope, releaseOne)
	compiled.Configs[0].SHA256 = "invalid"
	err := publisher.Publish(context.Background(), compiled, releaseTwo, time.Unix(100, 0))
	require.Error(t, err)
	require.Equal(t, releaseOne, getValue(t, client, activeKey(t, compiled.Scope)))
}
```

- [ ] **Step 2: Write failing immutability, concurrency, idempotency, and rollback tests**

```go
func TestPublishRejectsDifferentPayloadAtExistingReleaseKey(t *testing.T)
func TestConcurrentActiveChangeMakesPublishFailCAS(t *testing.T)
func TestPublishingIdenticalReleaseIsIdempotent(t *testing.T)
func TestRollbackVerifiesManifestAndCASUpdatesActive(t *testing.T)
func TestRollbackRejectsMissingOrCorruptRelease(t *testing.T)
func TestReleaseConflictErrorDoesNotContainPayload(t *testing.T)
```

The concurrency test pauses publication after its initial active read, changes active through a second client, resumes publication, and asserts `ErrConcurrentPublish` plus preservation of the second client's value.

- [ ] **Step 3: Run publisher tests and verify failure**

Run: `go test ./internal/configpublisher -v`

Expected: FAIL because the publisher package does not exist.

- [ ] **Step 4: Implement immutable, idempotent entry writes**

```go
var (
	ErrReleaseConflict       = errors.New("configuration release conflicts with existing data")
	ErrConcurrentPublish     = errors.New("configuration active release changed concurrently")
	ErrInvalidExistingRelease = errors.New("existing configuration release is invalid")
)

type Publisher struct {
	client         *clientv3.Client
	beforeActivate func()
}

func New(client *clientv3.Client) *Publisher
func (p *Publisher) Publish(ctx context.Context, compiled *configcompiler.CompiledProject, releaseID string, createdAt time.Time) error
func (p *Publisher) Rollback(ctx context.Context, scope configdist.ProjectScope, releaseID string) error
```

Before contacting etcd, `Publish` validates the project scope, full release ID, non-empty unique target set, deterministic payload bytes, declared checksum, and manifest sort order; any failure returns without writing a key. Then read `active` and retain both presence and `ModRevision`. For each payload, use an etcd transaction: if `Version(key) == 0`, put; otherwise get and require byte-for-byte equality. Write the manifest last using the same immutable rule. Verify the manifest and every listed checksum by reading from etcd before activation. `beforeActivate`, when non-nil, runs immediately before the activation transaction and exists only to make the concurrent-CAS test deterministic.

- [ ] **Step 5: Implement compare-and-swap activation and rollback**

For first publication compare `Version(active) == 0`; otherwise compare `ModRevision(active)` with the revision captured before release writes. The transaction performs exactly one `Put(active, releaseID)` on success. Return `ErrConcurrentPublish` when comparison fails.

`Rollback` reads and validates the target manifest and all payload checksums first, captures current active revision, then performs the same CAS update. Rollback never copies or rewrites release entries.

- [ ] **Step 6: Run publisher tests under the race detector**

Run: `go test -race ./internal/configpublisher -v`

Expected: PASS with no race reports.

- [ ] **Step 7: Commit publication and rollback**

```bash
git add internal/configpublisher
git commit -m "feat(config): publish immutable etcd releases"
```

---

### Task 7: `configctl` CLI and end-to-end flow

**Files:**
- Create: `cmd/configctl/main.go`
- Create: `cmd/configctl/app.go`
- Create: `cmd/configctl/app_test.go`
- Create: `cmd/configctl/testutil_test.go`

**Interfaces:**
- Consumes: `configcompiler.Scan`, `Compile`, `ValidateSchemas`, `RenderRedactedYAML`, `SOPSDecryptor`; `configpublisher.Publisher`.
- Produces: `configctl validate`, `configctl render`, `configctl publish`, `configctl rollback`.

Create these test helpers in `cmd/configctl/testutil_test.go`:

```go
const (
	releaseOne = "1111111111111111111111111111111111111111"
	releaseTwo = "2222222222222222222222222222222222222222"
)

func newTestApplication(t *testing.T) *application
func fixtureRoot(t *testing.T) string
func newPublishingTestApplication(t *testing.T) (*application, []string)
func publishingFixtureRoot(t *testing.T, version string) string
func writePublishedVersion(t *testing.T, root, version string)
func publishArgs(root string, endpoints []string, releaseID string) []string
func rollbackArgs(endpoints []string, releaseID string) []string
func newRuntimeClient(t *testing.T, endpoints []string, service, color, namespace string) *etcdconfig.Client
func outputString(t *testing.T, writer io.Writer) string
```

`newTestApplication` captures stdout/stderr in `bytes.Buffer` values, injects a fixture decryptor and fixed clock, and fails on unexpected etcd construction. `fixtureRoot` contains valid clear/blue documents plus a test encrypted fragment whose decryptor returns `actual-secret`. `publishingFixtureRoot` creates the end-to-end source tree and `writePublishedVersion` atomically rewrites only its plain version field. `newPublishingTestApplication` starts embedded etcd, permits its loopback HTTP endpoints through an explicit test-only endpoint validator injection, and registers cleanup. Argument helpers always include the full project scope; `newRuntimeClient` uses the same scope and a unique cache path and registers `Close`; `outputString` asserts the writer is a `*bytes.Buffer` before returning its text.

- [ ] **Step 1: Write failing validate and render command tests**

```go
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
```

- [ ] **Step 2: Write failing publish/rollback end-to-end test**

```go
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
```

- [ ] **Step 3: Run command tests and verify failure**

Run: `go test ./cmd/configctl -v`

Expected: FAIL because the command does not exist.

- [ ] **Step 4: Implement a thin injectable command application**

```go
type application struct {
	stdout              io.Writer
	stderr              io.Writer
	decryptor           configcompiler.Decryptor
	newEtcdClient       func(etcdOptions) (*clientv3.Client, error)
	validateEtcdEndpoint func(string) error
	now                 func() time.Time
}

type etcdOptions struct {
	Endpoints []string
	CACert    string
	Cert      string
	Key       string
	Username  string
	Password  string
}

func (a *application) run(ctx context.Context, args []string) int
func (a *application) runValidate(ctx context.Context, args []string) error
func (a *application) runRender(ctx context.Context, args []string) error
func (a *application) runPublish(ctx context.Context, args []string) error
func (a *application) runRollback(ctx context.Context, args []string) error
```

Use one `flag.FlagSet` per subcommand. Common source flags are `--root`, `--env`, `--cluster`, `--company`, and `--project`. Render adds `--service`, `--color` defaulting to `clear`, and `--namespace` defaulting to `application`. Publish requires `--release-id` matching `^[0-9a-f]{40}([0-9a-f]{24})?$`. Rollback requires the same release ID format.

Etcd flags are `--endpoints`, `--cacert`, `--cert`, and `--key`; credentials come from `ETCD_USERNAME` and `ETCD_PASSWORD`, never a password flag. Require cert/key together, build `tls.Config` with a non-empty trusted CA, and reject etcd endpoints that are not `https://` outside tests.

- [ ] **Step 5: Wire each command without leaking payloads**

`validate`: scan, compile, schema-validate, and print target counts only.

`render`: perform the same steps, select one exact target, and write only `RenderRedactedYAML`.

`publish`: perform the same steps, create etcd, publish, and print project identity plus release ID only.

`rollback`: create etcd, verify/activate the target release, and print project identity plus release ID only.

`main` installs `SOPSDecryptor{Binary: "sops"}`, real etcd construction, `time.Now`, signal-cancelable context, and exits with code 0 for success, 2 for usage errors, and 1 for validation/publish errors.

- [ ] **Step 6: Run command and end-to-end tests**

Run: `go test -race ./cmd/configctl -v`

Expected: PASS with no race reports and no secret values in captured stdout/stderr.

- [ ] **Step 7: Commit the CLI**

```bash
git add cmd/configctl
git commit -m "feat(config): add configctl release command"
```

---

### Task 8: Publisher documentation and complete verification

**Files:**
- Create: `cmd/configctl/README.md`
- Modify: `config/etcd/README.md`
- Modify: `config/README.md`
- Modify: `README.md`
- Test: `internal/configcompiler/*_test.go`
- Test: `internal/configpublisher/*_test.go`
- Test: `cmd/configctl/*_test.go`

**Interfaces:**
- Consumes: all compiler, publisher, command, and runtime functionality.
- Produces: an operator-facing repository layout and command guide plus complete verification evidence.

- [ ] **Step 1: Add CLI usage examples as command-parser tests**

```go
func TestHelpListsAllSubcommands(t *testing.T) {
	application := newTestApplication(t)
	exitCode := application.run(context.Background(), []string{"help"})
	require.Equal(t, 0, exitCode)
	for _, name := range []string{"validate", "render", "publish", "rollback"} {
		require.Contains(t, outputString(t, application.stdout), name)
	}
}
```

- [ ] **Step 2: Run help test**

Run: `go test ./cmd/configctl -run TestHelpListsAllSubcommands -v`

Expected: PASS.

- [ ] **Step 3: Document source layout and operational workflow**

`cmd/configctl/README.md` must include: directory tree, `{}` marker examples, namespace and secret filename rules, `.sops.yaml`/age setup, exact merge examples, optional schema sidecar convention, all four commands, environment-based etcd credentials, mTLS requirements, atomic release behavior, rollback, and explicit statements that render is always redacted and CI selection is independent of the command. Include concrete values for all three key classes: raw SHA text at `active`, a JSON manifest at `releases/<sha>/manifest`, and deterministic effective-config JSON at `releases/<sha>/<service>/<color>/<namespace>`. Define the future push-trigger contract without choosing a vendor: checkout the exact pushed commit, inject the SOPS identity and etcd credentials from protected CI secrets, run `configctl validate`, then `configctl publish --release-id <full-commit-sha>`; any nonzero exit leaves `active` unchanged and fails the job.

Cross-link this guide from `config/etcd/README.md`, `config/README.md`, and root `README.md`. Keep runtime initialization in `config/etcd/README.md`; do not duplicate the full publisher guide there.

- [ ] **Step 4: Run focused race tests**

Run: `go test -race ./internal/configdist ./internal/configcompiler ./internal/configpublisher ./config/etcd ./cmd/configctl`

Expected: PASS with no race reports.

- [ ] **Step 5: Format and tidy**

Run: `gofmt -w internal/configdist/*.go internal/configcompiler/*.go internal/configpublisher/*.go config/config.go config/etcd/*.go cmd/configctl/*.go`

Run: `go mod tidy`

Run: `git diff --check`

Expected: no formatting diff after a second `gofmt`, no unused module requirements, and no output from `git diff --check`.

- [ ] **Step 6: Run complete repository tests**

Run: `go test ./...`

Expected: PASS for all packages.

- [ ] **Step 7: Commit publisher documentation and final adjustments**

```bash
git add README.md config/README.md config/etcd/README.md cmd/configctl internal/configcompiler internal/configpublisher internal/configdist go.mod go.sum
git commit -m "docs(config): document GitOps configuration publishing"
```

---

## Self-Review Record

- **Spec coverage:** §3 directory declaration and namespace union → Task 1; §3.2 deterministic merge/no-delete semantics → Task 2; §4 SOPS + age boundary → Tasks 2–3 and 8; §5.1 three etcd value forms → Tasks 6 and 8; §5.2 validate/render/publish/rollback → Tasks 6–7; §5.3 generic and optional-schema validation → Tasks 1–4; §7 publisher credentials/mTLS → Tasks 7–8; §8 compiler and end-to-end tests → all tasks, especially 6–8.
- **Placeholder scan:** every fixture/helper referenced by a test has an exact signature and owner; release IDs are full lowercase Git SHAs; no deferred implementation or CI-vendor choice is required.
- **Type consistency:** this plan consumes the runtime plan's `configdist` types; `CompiledProject.Configs` feeds `Publisher.Publish`; manifest entries identify the same `Target` triplet; `configctl` is a thin adapter and does not duplicate compiler or publisher logic.
