# etcd 配置编译器与发布器实施计划

> **面向实施者：** 必须使用 `superpowers:subagent-driven-development`（推荐）或 `superpowers:executing-plans`，逐项执行本计划。所有步骤使用复选框（`- [ ]`）跟踪进度。

**目标：** 构建 `configctl`。它是一个采用确定性目录扫描的配置编译器和发布器，能够在内存中解密 SOPS 片段、生成完整有效配置、校验可选 JSON Schema、写入不可变 etcd release，并以原子方式激活或回滚 release。

**架构：** `internal/configcompiler` 负责文件系统发现、YAML 规范化、继承合并、敏感路径跟踪、schema 校验和脱敏渲染。`internal/configpublisher` 负责 etcd 不可变写入、release manifest 校验、CAS 激活和回滚。`cmd/configctl` 是建立在这些包上的轻量标准库 CLI，既可在本地运行，也可原样接入未来的 CI 流程。

**技术栈：** Go 1.25.5、etcd client/server v3.6.7、`github.com/goccy/go-yaml` v1.19.2、`github.com/santhosh-tekuri/jsonschema/v6` v6.0.3、外部 `sops` CLI、`github.com/stretchr/testify`。

**设计文档：** `docs/superpowers/specs/2026-09-14-etcd-config-center-design.md`

## 全局约束

- 必须先执行 `docs/superpowers/plans/2026-09-14-etcd-config-runtime-client.md` 的任务 1；本计划直接复用 `internal/configdist`，不重复定义 release 键或 manifest 类型。
- 集中式 Git 仓库是配置的唯一来源。服务、颜色和 namespace 由目录结构声明，不维护额外的项目 manifest。
- 合并顺序为项目 `clear`、服务 `clear`、服务 color；不支持项目级非 clear 颜色。
- map 递归合并；标量和数组整体覆盖低优先级层；跨层类型变化失败；不能删除继承键。
- 每个服务都必须提供 `clear/application.yaml`；内容为 `{}` 的源文件可以声明一个没有差异配置的服务或颜色。
- 密钥文件命名为 `<namespace>.secrets.sops.yaml`，只在内存中解密，并且不能与同一层普通文件中的叶子键重复。
- 一次发布将整个项目编译为一个不可变的 Git-SHA release；所有配置值和 manifest 验证完成后，只修改项目级 `active` 键。
- `validate` 不连接 etcd；`render` 始终脱敏由密钥文件产生的值；`publish` 和错误信息不得输出有效配置内容。
- 具体 CI 平台、外部密钥管理系统、release 清理策略和管理 UI 不在本计划范围内。

---

### 任务 1：目录扫描器和源配置声明模型

**文件：**
- 新建：`internal/configcompiler/model.go`
- 新建：`internal/configcompiler/scanner.go`
- 新建：`internal/configcompiler/scanner_test.go`

**接口关系：**
- 依赖：`configdist.ProjectScope`。
- 产出：`configcompiler.SourceProject`、`SourceService`、`SourceLayer`、`Target`、`Scan`、`SourceProject.Targets`。

在 `scanner_test.go` 顶部创建以下测试辅助函数：

```go
func writeProjectTree(t *testing.T, files map[string]string) string
func testProjectScope() configdist.ProjectScope
```

`writeProjectTree` 在 `t.TempDir()` 下创建唯一根目录，只创建测试数据明确指定的父目录，以 `0600` 权限写入文件，并拒绝绝对路径或包含父目录穿越的测试路径。`testProjectScope` 返回编译器测试统一使用的 `prod/china/acme/account` 作用域。

- [ ] **步骤 1：编写会失败的合法目录树和发现测试**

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

- [ ] **步骤 2：编写会失败的非法目录拒绝测试**

```go
func TestScanRejectsMissingClearApplication(t *testing.T)
func TestScanRejectsProjectBlueDirectory(t *testing.T)
func TestScanRejectsUnknownFilesAndSymlinks(t *testing.T)
func TestScanRejectsSchemaOutsideServiceClear(t *testing.T)
func TestScanRejectsSecretFileWithoutMatchingNamespaceName(t *testing.T)
```

每个测试只创建一种非法目录树，断言 `errors.Is(err, ErrInvalidSourceTree)`，并确认错误信息包含对应的相对路径。

- [ ] **步骤 3：运行扫描器测试并确认失败**

运行：`go test ./internal/configcompiler -run 'TestScan' -v`

预期：失败，因为对应包和扫描器尚不存在。

- [ ] **步骤 4：实现源配置模型**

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

使用 `os.ReadDir` 和 `DirEntry.Type`；扫描的每一级都拒绝符号链接。service/color/namespace 路径段只接受 `^[A-Za-z0-9][A-Za-z0-9._-]*$`，保留 `_project`，解析时先识别 `.secrets.sops.yaml`，再识别通用 `.yaml` 后缀；除此之外只允许位于服务 clear 目录的 `.schema.json` 辅助文件。每个服务必须存在普通的 `clear/application.yaml`，返回目标按 service、color、namespace 排序。

- [ ] **步骤 5：运行扫描器测试**

运行：`go test ./internal/configcompiler -run 'TestScan' -v`

预期：通过。

- [ ] **步骤 6：提交源配置发现功能**

```bash
git add internal/configcompiler/model.go internal/configcompiler/scanner.go internal/configcompiler/scanner_test.go
git commit -m "feat(config): discover configuration source tree"
```

---

### 任务 2：YAML 加载、继承合并和编译结果

**文件：**
- 新建：`internal/configcompiler/loader.go`
- 新建：`internal/configcompiler/merge.go`
- 新建：`internal/configcompiler/compiler.go`
- 新建：`internal/configcompiler/compiler_test.go`
- 修改：`go.mod`
- 修改：`go.sum`

**接口关系：**
- 依赖：`SourceProject.Targets`、`SourceProject.Layers`、`configdist.Encode`、`configdist.Checksum`。
- 产出：`Decryptor`、`Document`、`EffectiveConfig`、`CompiledProject`、`Compile`。

在 `compiler_test.go` 中创建编译器测试共用的辅助类型和函数：

```go
type rejectSecrets struct{}

func (rejectSecrets) Decrypt(context.Context, string) ([]byte, error)

type staticDecryptor struct {
	content []byte
}

func (d staticDecryptor) Decrypt(context.Context, string) ([]byte, error)
func scanFixture(t *testing.T, files map[string]string) *SourceProject
```

`rejectSecrets.Decrypt` 返回固定测试错误；`staticDecryptor.Decrypt` 返回其内容的副本；`scanFixture` 组合 `writeProjectTree`、`testProjectScope` 和 `Scan`，一旦扫描失败就立即终止测试。

- [ ] **步骤 1：编写会失败的合并与编译测试**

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

- [ ] **步骤 2：运行编译器测试并确认失败**

运行：`go test ./internal/configcompiler -run 'TestCompile' -v`

预期：失败，因为加载和编译逻辑尚不存在。

- [ ] **步骤 3：定义明确的编译接口**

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

敏感路径使用 RFC 6901 JSON Pointer，不使用点号路径，避免配置键本身使脱敏路径产生歧义。

- [ ] **步骤 4：实现 YAML 规范化和合并规则**

普通文件通过 `os.ReadFile` 读取；密钥文件只能通过 `Decryptor` 解密。使用 `github.com/goccy/go-yaml` 解码为 `map[string]any`，将嵌套映射统一规范化为 `map[string]any`，拒绝非对象根节点和重复 YAML 键，并将 `nil` 保留为普通值而不是解释为删除操作。原始解析错误可能包含源文件内容，因此不得直接包装；只返回固定错误类型、文件路径，以及能够安全提取的行列信息。

实现以下函数：

```go
func loadPlain(path string) (Document, error)
func loadSecret(ctx context.Context, path string, decryptor Decryptor) (Document, error)
func mergeDisjoint(plain, secret Document) (Document, error)
func overlay(base, higher Document) (Document, error)
func collectLeafPointers(value map[string]any) map[string]struct{}
```

`mergeDisjoint` 拒绝重复的叶子 JSON Pointer。`overlay` 对 map/map 递归合并，对标量/标量和 slice/slice 整体覆盖；遇到 map/标量、标量/map、slice/标量或标量/slice 的跨层变化时返回 `ErrTypeConflict`。所有写入结果的 map 和 slice 都必须深拷贝，确保不同编译目标不会共享可变集合。

- [ ] **步骤 5：生成确定性的配置值和校验和**

对于每个已经排序的目标，依次加载项目 clear、服务 clear 和服务 color 层；对所有参与合并的密钥文档取敏感路径并集；使用 `configdist.Encode` 编码，并通过 `configdist.Checksum` 填充 SHA-256。目标 color 为 `clear` 时，服务 clear 层不能重复应用。

- [ ] **步骤 6：运行编译器测试并整理依赖**

运行：`go test ./internal/configcompiler -run 'TestCompile' -v`

预期：通过。

运行：`go mod tidy`

预期：项目已经间接使用 `github.com/goccy/go-yaml v1.19.2`，执行后它被移动到直接依赖区域，版本保持不变。

- [ ] **步骤 7：提交确定性编译实现**

```bash
git add internal/configcompiler go.mod go.sum
git commit -m "feat(config): compile effective configuration payloads"
```

---

### 任务 3：SOPS 命令解密器

**文件：**
- 新建：`internal/configcompiler/sops.go`
- 新建：`internal/configcompiler/sops_test.go`

**接口关系：**
- 依赖：`Decryptor`。
- 产出：实现 `Decryptor` 的 `SOPSDecryptor`。

- [ ] **步骤 1：编写会失败的命令构造和防泄漏测试**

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

使用标准 Go 辅助进程测试模式，使测试不依赖本机安装 SOPS 二进制程序。

在 `sops_test.go` 中定义以下辅助函数：

```go
func helperSOPSBinary(t *testing.T) string
func failingHelperSOPSBinary(t *testing.T, forbidden string) string
func TestSOPSHelperProcess(t *testing.T)
```

每个辅助函数通过 `t.Setenv` 设置测试标记，在 `t.TempDir()` 下写入一个可执行包装脚本。该脚本执行 `os.Args[0] -test.run=^TestSOPSHelperProcess$ -- "$@"`，辅助函数返回脚本路径。未设置标记时，`TestSOPSHelperProcess` 正常返回；处于辅助进程模式时，它断言 `--` 后面的参数严格为 `decrypt --input-type yaml --output-type yaml <path>`，然后选择向 stdout 写入测试明文并以 0 退出，或者向 stderr 写入禁止泄露的值并以非 0 退出。生产错误不得暴露任一输出流的内容。

- [ ] **步骤 2：运行 SOPS 测试并确认失败**

运行：`go test ./internal/configcompiler -run 'TestSOPSDecryptor' -v`

预期：失败，因为 `SOPSDecryptor` 尚不存在。

- [ ] **步骤 3：实现仅在内存中进行的 SOPS 解密**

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

返回错误时不得包含 stdout 或 stderr。保留调用方环境，使 `SOPS_AGE_KEY`、`SOPS_AGE_KEY_FILE` 或未来的 KMS 凭证无需包级特殊处理即可生效。

- [ ] **步骤 4：运行 SOPS 和编译器测试**

运行：`go test ./internal/configcompiler -run 'TestSOPSDecryptor|TestCompile' -v`

预期：通过。

- [ ] **步骤 5：提交 SOPS 集成**

```bash
git add internal/configcompiler/sops.go internal/configcompiler/sops_test.go
git commit -m "feat(config): decrypt SOPS source fragments"
```

---

### 任务 4：可选的服务级 JSON Schema 校验

**文件：**
- 修改：`internal/configcompiler/scanner.go`
- 新建：`internal/configcompiler/schema.go`
- 新建：`internal/configcompiler/schema_test.go`
- 修改：`go.mod`
- 修改：`go.sum`

**接口关系：**
- 依赖：`SourceService.Schemas`、`CompiledProject.Configs`。
- 产出：`ValidateSchemas`。

- [ ] **步骤 1：按已审核版本增加 schema 依赖**

运行：`go get github.com/santhosh-tekuri/jsonschema/v6@v6.0.3`

预期：`go.mod` 将该 v6 模块加入直接依赖。

- [ ] **步骤 2：编写会失败的可选 schema 测试**

Schema 文件约定为 `service/clear/<namespace>.schema.json`；它校验该服务、该 namespace 下每一种 color 的最终有效配置。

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

- [ ] **步骤 3：运行 schema 测试并确认失败**

运行：`go test ./internal/configcompiler -run 'TestValidateSchemas' -v`

预期：失败，因为 schema 校验尚不存在。

- [ ] **步骤 4：实现仅允许本地文件的离线 schema 校验**

```go
var ErrSchemaValidation = errors.New("configuration schema validation failed")

func ValidateSchemas(source *SourceProject, compiled *CompiledProject) error
```

使用 `jsonschema.NewCompiler()` 和 `Compiler.Compile(fileURL)` 编译每个 schema 辅助文件，通过 `Schema.Validate` 校验对应的 `EffectiveConfig.Data`。错误只报告目标标识、schema/实例位置和失败关键字；原始校验错误可能包含实例值，因此不得直接包装或输出。允许标准 `$schema` 方言标识，但拒绝指向非本地 HTTP/HTTPS 地址的 `$ref`，确保校验确定且可离线执行。本地 `$ref` 文件经过 `filepath.EvalSymlinks` 和 `filepath.Rel` 检查后必须仍位于项目根目录内。

- [ ] **步骤 5：运行 schema 和编译器测试**

运行：`go test ./internal/configcompiler -run 'TestValidateSchemas|TestCompile' -v`

预期：通过。

运行：`go mod tidy`

预期：依赖文件保持稳定，并包含 `github.com/santhosh-tekuri/jsonschema/v6 v6.0.3`。

- [ ] **步骤 6：提交 schema 支持**

```bash
git add internal/configcompiler/scanner.go internal/configcompiler/schema.go internal/configcompiler/schema_test.go go.mod go.sum
git commit -m "feat(config): validate effective config schemas"
```

---

### 任务 5：面向人工查看的脱敏渲染

**文件：**
- 新建：`internal/configcompiler/render.go`
- 新建：`internal/configcompiler/render_test.go`

**接口关系：**
- 依赖：`EffectiveConfig.Data`、`EffectiveConfig.SensitivePaths`。
- 产出：`RenderRedactedYAML`。

- [ ] **步骤 1：编写会失败的脱敏测试**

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

- [ ] **步骤 2：运行渲染测试并确认失败**

运行：`go test ./internal/configcompiler -run 'TestRenderRedactedYAML' -v`

预期：失败，因为渲染功能尚不存在。

- [ ] **步骤 3：实现先克隆后脱敏**

```go
func RenderRedactedYAML(effective EffectiveConfig) ([]byte, error)
func redactPointer(root map[string]any, pointer string) error
```

先深拷贝数据，将每个敏感叶子值替换为字面量 `<redacted>`，通过确定性的中间 JSON 往返过程对键排序，然后编码为 YAML。敏感 Pointer 缺失或格式错误时必须报错，因为静默保留可见密钥是不安全的。不得增加未脱敏渲染 API 或 CLI 开关。

- [ ] **步骤 4：运行渲染和编译器测试**

运行：`go test ./internal/configcompiler -run 'TestRenderRedactedYAML|TestCompile' -v`

预期：通过。

- [ ] **步骤 5：提交脱敏渲染实现**

```bash
git add internal/configcompiler/render.go internal/configcompiler/render_test.go
git commit -m "feat(config): render redacted effective configs"
```

---

### 任务 6：不可变 release 发布和回滚

**文件：**
- 新建：`internal/configpublisher/publisher.go`
- 新建：`internal/configpublisher/publisher_test.go`
- 新建：`internal/configpublisher/testutil_test.go`

**接口关系：**
- 依赖：`configcompiler.CompiledProject`、`configdist.Manifest`、键构造函数、确定性编码和校验和。
- 产出：`configpublisher.Publisher`、`Publisher.Publish`、`Publisher.Rollback`、`ErrReleaseConflict`、`ErrConcurrentPublish`、`ErrInvalidExistingRelease`。

创建 `testutil_test.go`，定义以下测试辅助项：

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

复用 `registry/etcd/testutil_test.go` 中隔离的嵌入式 etcd 模式。`compiledProjectFixture` 返回两个确定性目标，配置值与校验和必须匹配；读取辅助函数要求目标键恰好只有一个值，并通过 `configdist` 解码；`activateFixture` 只写入显式传入作用域的 active 键。

- [ ] **步骤 1：使用嵌入式 etcd 编写会失败的完整发布测试**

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

- [ ] **步骤 2：编写会失败的不可变性、并发、幂等和回滚测试**

```go
func TestPublishRejectsDifferentPayloadAtExistingReleaseKey(t *testing.T)
func TestConcurrentActiveChangeMakesPublishFailCAS(t *testing.T)
func TestPublishingIdenticalReleaseIsIdempotent(t *testing.T)
func TestRollbackVerifiesManifestAndCASUpdatesActive(t *testing.T)
func TestRollbackRejectsMissingOrCorruptRelease(t *testing.T)
func TestReleaseConflictErrorDoesNotContainPayload(t *testing.T)
```

并发测试在发布器首次读取 active 后暂停，通过第二个客户端修改 active，再恢复发布；测试需要断言返回 `ErrConcurrentPublish`，并且第二个客户端写入的值仍被保留。

- [ ] **步骤 3：运行发布器测试并确认失败**

运行：`go test ./internal/configpublisher -v`

预期：失败，因为发布器包尚不存在。

- [ ] **步骤 4：实现不可变且幂等的条目写入**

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

连接 etcd 之前，`Publish` 先校验项目作用域、完整 release ID、非空且不重复的目标集合、确定性配置字节、声明的校验和以及 manifest 排序；任何失败都直接返回，不写入任何键。随后读取 `active`，同时保留其是否存在和 `ModRevision`。每份配置值都通过 etcd 事务写入：若 `Version(key) == 0` 则写入，否则读取现有值并要求逐字节相同。manifest 最后写入，并遵循相同的不可变规则。激活前再次从 etcd 读取并验证 manifest 及其列出的每个校验和。`beforeActivate` 非 nil 时在激活事务前立即执行，只用于使并发 CAS 测试具有确定性。

- [ ] **步骤 5：实现 CAS 激活和回滚**

首次发布比较 `Version(active) == 0`；否则，将 `ModRevision(active)` 与写 release 之前捕获的 revision 比较。比较成功后，事务只执行一次 `Put(active, releaseID)`；比较失败则返回 `ErrConcurrentPublish`。

`Rollback` 先读取并验证目标 manifest 及全部配置校验和，再捕获当前 active revision，并执行相同的 CAS 更新。回滚不复制也不重写任何 release 条目。

- [ ] **步骤 6：在竞态检测器下运行发布器测试**

运行：`go test -race ./internal/configpublisher -v`

预期：通过，且无数据竞态报告。

- [ ] **步骤 7：提交发布和回滚实现**

```bash
git add internal/configpublisher
git commit -m "feat(config): publish immutable etcd releases"
```

---

### 任务 7：`configctl` CLI 和端到端流程

**文件：**
- 新建：`cmd/configctl/main.go`
- 新建：`cmd/configctl/app.go`
- 新建：`cmd/configctl/app_test.go`
- 新建：`cmd/configctl/testutil_test.go`

**接口关系：**
- 依赖：`configcompiler.Scan`、`Compile`、`ValidateSchemas`、`RenderRedactedYAML`、`SOPSDecryptor`，以及 `configpublisher.Publisher`。
- 产出：`configctl validate`、`configctl render`、`configctl publish`、`configctl rollback`。

在 `cmd/configctl/testutil_test.go` 中创建以下测试辅助项：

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

`newTestApplication` 使用 `bytes.Buffer` 捕获 stdout/stderr，注入测试解密器和固定时钟，并在意外构造 etcd 客户端时使测试失败。`fixtureRoot` 包含合法的 clear/blue 文档，以及解密后返回 `actual-secret` 的测试密文片段。`publishingFixtureRoot` 创建端到端源目录树；`writePublishedVersion` 只原子改写其中的普通 version 字段。`newPublishingTestApplication` 启动嵌入式 etcd，通过显式注入的测试 endpoint 校验器允许 loopback HTTP 地址，并注册清理逻辑。参数辅助函数始终包含完整项目作用域；`newRuntimeClient` 使用相同作用域和唯一缓存路径，并注册 `Close`；`outputString` 先断言 writer 是 `*bytes.Buffer`，再返回其文本。

- [ ] **步骤 1：编写会失败的 validate 和 render 命令测试**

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

- [ ] **步骤 2：编写会失败的 publish/rollback 端到端测试**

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

- [ ] **步骤 3：运行命令测试并确认失败**

运行：`go test ./cmd/configctl -v`

预期：失败，因为命令尚不存在。

- [ ] **步骤 4：实现轻量且可注入依赖的命令应用**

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

每个子命令使用独立的 `flag.FlagSet`。公共源配置参数为 `--root`、`--env`、`--cluster`、`--company`、`--project`。Render 额外提供 `--service`、默认值为 `clear` 的 `--color`，以及默认值为 `application` 的 `--namespace`。Publish 要求 `--release-id` 匹配 `^[0-9a-f]{40}([0-9a-f]{24})?$`；Rollback 使用相同 release ID 格式。

Etcd 参数为 `--endpoints`、`--cacert`、`--cert`、`--key`；用户名和密码只从 `ETCD_USERNAME`、`ETCD_PASSWORD` 获取，不提供密码命令行参数。cert/key 必须同时提供，使用非空可信 CA 构造 `tls.Config`；除测试外，拒绝不是 `https://` 的 etcd endpoint。

- [ ] **步骤 5：连接各命令流程且不泄露配置值**

`validate`：扫描、编译并执行 schema 校验，只输出目标数量。

`render`：执行相同步骤，选择一个精确目标，只输出 `RenderRedactedYAML` 的结果。

`publish`：执行相同步骤，创建 etcd 客户端并发布，只输出项目标识和 release ID。

`rollback`：创建 etcd 客户端，验证并激活目标 release，只输出项目标识和 release ID。

`main` 注入 `SOPSDecryptor{Binary: "sops"}`、真实 etcd 构造函数、`time.Now` 和可由系统信号取消的 context。成功退出码为 0，参数用法错误为 2，校验或发布错误为 1。

- [ ] **步骤 6：运行命令和端到端测试**

运行：`go test -race ./cmd/configctl -v`

预期：通过，无数据竞态报告，捕获的 stdout/stderr 中不包含密钥值。

- [ ] **步骤 7：提交 CLI 实现**

```bash
git add cmd/configctl
git commit -m "feat(config): add configctl release command"
```

---

### 任务 8：发布器文档和完整验证

**文件：**
- 新建：`cmd/configctl/README.md`
- 修改：`config/etcd/README.md`
- 修改：`config/README.md`
- 修改：`README.md`
- 测试：`internal/configcompiler/*_test.go`
- 测试：`internal/configpublisher/*_test.go`
- 测试：`cmd/configctl/*_test.go`

**接口关系：**
- 依赖：全部编译器、发布器、命令行和运行时功能。
- 产出：面向运维人员的仓库布局与命令指南，以及完整验证证据。

- [ ] **步骤 1：将 CLI 用法示例写成命令解析测试**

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

- [ ] **步骤 2：运行帮助信息测试**

运行：`go test ./cmd/configctl -run TestHelpListsAllSubcommands -v`

预期：通过。

- [ ] **步骤 3：记录源配置布局和运维流程**

`cmd/configctl/README.md` 必须包括：目录树、`{}` 标记示例、namespace 和密钥文件命名规则、`.sops.yaml`/age 配置、准确的合并示例、可选 schema 辅助文件约定、四个命令、通过环境变量传入 etcd 凭证、mTLS 要求、发布账号项目前缀写权限与运行时账号项目前缀只读权限（隔离边界为项目：etcd 原生授权无法表达跨 release 的服务级前缀）、原子 release 行为、回滚、release 不清理导致的 etcd 存储增长与压缩/配额注意事项，以及“render 始终脱敏”“CI 落地前本地发布可绕过 Git 评审”和“CI 选型与命令无关”的明确说明。还要给出三类键的具体值示例：`active` 保存原始 SHA 文本，`releases/<sha>/manifest` 保存 JSON manifest，`releases/<sha>/<service>/<color>/<namespace>` 保存确定性有效配置 JSON。在不选择 CI 厂商的前提下定义未来 push 触发契约：检出被推送的准确 commit，从受保护 CI 密钥注入 SOPS identity 和 etcd 凭证，先执行 `configctl validate`，再执行 `configctl publish --release-id <full-commit-sha>`；任一命令非 0 退出都不得改变 `active`，并使任务失败。

在 `config/etcd/README.md`、`config/README.md` 和根目录 `README.md` 中链接该指南。运行时初始化说明保留在 `config/etcd/README.md`，不要在那里重复完整发布器指南。

- [ ] **步骤 4：运行专项竞态测试**

运行：`go test -race ./internal/configdist ./internal/configcompiler ./internal/configpublisher ./config/etcd ./cmd/configctl`

预期：通过，且无数据竞态报告。

- [ ] **步骤 5：格式化并整理依赖**

运行：`gofmt -w internal/configdist/*.go internal/configcompiler/*.go internal/configpublisher/*.go config/config.go config/etcd/*.go cmd/configctl/*.go`

运行：`go mod tidy`

运行：`git diff --check`

预期：第二次执行 `gofmt` 不产生差异，没有未使用的模块依赖，`git diff --check` 无输出。

- [ ] **步骤 6：运行完整仓库测试**

运行：`go test ./...`

预期：全部包测试通过。

- [ ] **步骤 7：提交发布器文档和最终调整**

```bash
git add README.md config/README.md config/etcd/README.md cmd/configctl internal/configcompiler internal/configpublisher internal/configdist go.mod go.sum
git commit -m "docs(config): document GitOps configuration publishing"
```

---

## 自审记录

- **设计覆盖：** §3 目录声明和 namespace 并集 → 任务 1；§3.2 确定性合并和不可删除语义 → 任务 2；§4 SOPS + age 边界 → 任务 2–3、8；§5.1 三类 etcd 值结构 → 任务 6、8；§5.2 validate/render/publish/rollback → 任务 6–7；§5.3 通用校验和可选 schema 校验 → 任务 1–4；§7 发布凭证/mTLS → 任务 7–8；§8 编译器和端到端测试 → 全部任务，重点是任务 6–8。
- **占位项检查：** 测试引用的每个 fixture/辅助函数都有明确签名和所属文件；release ID 都是完整的小写 Git SHA；实施不依赖尚未确定的 CI 厂商。
- **类型一致性：** 本计划复用运行时计划中的 `configdist` 类型；`CompiledProject.Configs` 作为 `Publisher.Publish` 的输入；manifest 条目使用相同的 `Target` 三元组；`configctl` 只是适配层，不重复编译器或发布器逻辑。
