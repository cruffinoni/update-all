package updater

import (
	"bytes"
	"context"
	"embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

//go:embed builtin/*.yaml
var builtinFS embed.FS

// ManifestVersion is the only YAML manifest schema version accepted.
const ManifestVersion = 1

const (
	defaultErrorLines  = 20
	checkOutputLimit   = 200
	manifestFileSuffix = ".yaml"
	promptAuto         = "auto"
	promptSudo         = "sudo"
	promptAskpass      = "askpass"
	modeSequential     = "sequential"
	modeParallel       = "parallel"
	shellBashName      = "bash"
	shellLoginName     = "login"
)

var (
	slugRE        = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)
	ansiEscapeRE  = regexp.MustCompile(`\x1b\[[0-9;]*[A-Za-z]`)
	validPlatform = map[string]bool{
		"aix": true, "android": true, "darwin": true, "dragonfly": true,
		"freebsd": true, "hurd": true, "illumos": true, "ios": true,
		"js": true, "linux": true, "netbsd": true, "openbsd": true,
		"plan9": true, "solaris": true, "wasip1": true, "windows": true, "zos": true,
	}
)

// limitedBuffer stores at most limit bytes and discards later writes so a
// noisy check cannot consume unbounded memory.
type limitedBuffer struct {
	limit int
	data  []byte
}

// Write appends p up to the buffer limit and always reports a full write.
func (b *limitedBuffer) Write(p []byte) (int, error) {
	remaining := b.limit - len(b.data)
	if remaining > 0 {
		if len(p) < remaining {
			remaining = len(p)
		}
		b.data = append(b.data, p[:remaining]...)
	}
	return len(p), nil
}

// String returns the stored prefix.
func (b *limitedBuffer) String() string {
	return string(b.data)
}

// manifestDoc is the decoded form of one YAML manifest.
type manifestDoc struct {
	name            string
	description     string
	check           string
	steps           []Step
	mode            string
	order           int
	requiresOS      bool
	continueOnError bool
	errorLines      int
	shell           string
	env             map[string]string
}

// sanitizeCheckDetail strips terminal control sequences, collapses whitespace
// into one line, and clips overly long probe output.
func sanitizeCheckDetail(raw string) string {
	raw = ansiEscapeRE.ReplaceAllString(raw, "")
	raw = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, raw)
	detail := strings.Join(strings.Fields(raw), " ")
	if len([]rune(detail)) > checkOutputLimit {
		detail = string([]rune(detail)[:checkOutputLimit]) + "…"
	}
	return detail
}

// probeScript runs a five-second bounded non-login check script. Checks run
// without login profiles so probing cannot trigger profile side effects.
func probeScript(ctx context.Context, script string, dir string, env []string) error {
	probeCtx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	cmd := shellCommand(probeCtx, shellArgv(ShellBash, script, false)...)
	if dir != "" {
		cmd.Dir = dir
	}
	if len(env) > 0 {
		cmd.Env = WithEnv(env)
	}
	output := &limitedBuffer{limit: checkOutputLimit * 4}
	cmd.Stdout = output
	cmd.Stderr = output
	err := cmd.Run()
	if err == nil {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if probeCtx.Err() != nil {
		return probeCtx.Err()
	}
	exit, ok := errors.AsType[*exec.ExitError](err)
	if !ok {
		return err
	}
	if exit.ExitCode() == 1 {
		return ErrUnavailable
	}
	detail := sanitizeCheckDetail(output.String())
	if detail == "" {
		return fmt.Errorf("check exited %d", exit.ExitCode())
	}
	return fmt.Errorf("check exited %d: %s", exit.ExitCode(), detail)
}

// checkFunc builds a cancellable availability probe from a manifest script.
func checkFunc(script string, dir string, env []string) func(context.Context) error {
	return func(ctx context.Context) error {
		return probeScript(ctx, script, dir, env)
	}
}

// sortedEnv converts an environment mapping into deterministic KEY=value
// entries.
func sortedEnv(env map[string]string) []string {
	if len(env) == 0 {
		return nil
	}
	keys := make([]string, 0, len(env))
	for key := range env {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	entries := make([]string, 0, len(keys))
	for _, key := range keys {
		entries = append(entries, key+"="+env[key])
	}
	return entries
}

// buildUpdater compiles a validated manifest into a runtime updater.
func buildUpdater(slug string, doc manifestDoc, dir string) Updater {
	env := sortedEnv(doc.env)
	shell := ShellBash
	if doc.shell == shellLoginName {
		shell = ShellLogin
	}
	u := Updater{
		Label:       slug,
		Name:        doc.name,
		Description: doc.description,
		Steps:       doc.steps,
		Env:         env,
		Check:       checkFunc(doc.check, dir, env),
		Sequential:  doc.mode == modeSequential,
		RequiresOS:  doc.requiresOS,
		Order:       doc.order,
		StopOnError: !doc.continueOnError,
		ErrorLines:  doc.errorLines,
		Shell:       shell,
		Dir:         dir,
	}
	for _, step := range doc.steps {
		if step.Prompt == PromptSudo {
			u.NeedsSudo = true
		}
	}
	return u
}

// sortUpdaters orders explicit manifest order first, then unspecified order,
// with the slug as a stable tie-breaker.
func sortUpdaters(updaters []Updater) {
	sort.SliceStable(updaters, func(i, j int) bool {
		a, b := updaters[i], updaters[j]
		if a.Order != b.Order {
			if a.Order == 0 {
				return false
			}
			if b.Order == 0 {
				return true
			}
			return a.Order < b.Order
		}
		return a.Label < b.Label
	})
}

// mappingFields returns the child nodes of a mapping by key, rejecting unknown
// and duplicate keys.
func mappingFields(node *yaml.Node, allowed map[string]bool) (map[string]*yaml.Node, error) {
	if node.Kind != yaml.MappingNode {
		return nil, errors.New("expected a YAML mapping")
	}
	if len(node.Content)%2 != 0 {
		return nil, errors.New("malformed YAML mapping")
	}
	fields := make(map[string]*yaml.Node, len(node.Content)/2)
	for i := 0; i < len(node.Content); i += 2 {
		keyNode, valueNode := node.Content[i], node.Content[i+1]
		if keyNode.Kind != yaml.ScalarNode {
			return nil, errors.New("mapping keys must be strings")
		}
		key := keyNode.Value
		if !allowed[key] {
			return nil, fmt.Errorf("unknown field %q", key)
		}
		if _, duplicate := fields[key]; duplicate {
			return nil, fmt.Errorf("duplicate field %q", key)
		}
		fields[key] = valueNode
	}
	return fields, nil
}

// stringValue validates a scalar string and returns its value.
func stringValue(label string, node *yaml.Node) (string, error) {
	if node.Kind != yaml.ScalarNode || node.Tag != "!!str" {
		return "", fmt.Errorf("%s must be a string", label)
	}
	return node.Value, nil
}

// requiredString reads a required non-empty string field.
func requiredString(fields map[string]*yaml.Node, name string) (string, error) {
	node, ok := fields[name]
	if !ok {
		return "", fmt.Errorf("%s is required", name)
	}
	value, err := stringValue(name, node)
	if err != nil {
		return "", err
	}
	value = strings.TrimSpace(value)
	if value == "" {
		return "", fmt.Errorf("%s must not be empty", name)
	}
	return value, nil
}

// intField parses a required integer scalar.
func intField(label string, node *yaml.Node) (int, error) {
	if node.Kind != yaml.ScalarNode || (node.Tag != "!!int" && node.Tag != "!!str") {
		return 0, fmt.Errorf("%s must be an integer", label)
	}
	value, err := strconv.Atoi(node.Value)
	if err != nil {
		return 0, fmt.Errorf("%s must be an integer", label)
	}
	return value, nil
}

// boolField parses a boolean scalar.
func boolField(label string, node *yaml.Node) (bool, error) {
	if node.Kind != yaml.ScalarNode || node.Tag != "!!bool" {
		return false, fmt.Errorf("%s must be a boolean", label)
	}
	value, err := strconv.ParseBool(node.Value)
	if err != nil {
		return false, fmt.Errorf("%s must be a boolean", label)
	}
	return value, nil
}

// decodeDocument decodes exactly one YAML document and rejects trailing ones.
func decodeDocument(data []byte) (*yaml.Node, error) {
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	var root yaml.Node
	if err := decoder.Decode(&root); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("manifest is empty")
		}
		return nil, fmt.Errorf("decode YAML: %w", err)
	}
	var extra yaml.Node
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, errors.New("manifest must contain exactly one YAML document")
		}
		return nil, fmt.Errorf("decode YAML: %w", err)
	}
	node := &root
	if node.Kind == yaml.DocumentNode && len(node.Content) == 1 {
		node = node.Content[0]
	}
	if node.Kind != yaml.MappingNode {
		return nil, errors.New("manifest root must be a YAML mapping")
	}
	return node, nil
}

// parseEnv decodes KEY: value environment entries.
func parseEnv(node *yaml.Node) (map[string]string, error) {
	if node.Kind != yaml.MappingNode {
		return nil, errors.New("execution.env must be a mapping of keys to scalar values")
	}
	if len(node.Content)%2 != 0 {
		return nil, errors.New("execution.env: malformed YAML mapping")
	}
	env := make(map[string]string, len(node.Content)/2)
	for i := 0; i < len(node.Content); i += 2 {
		keyNode, valueNode := node.Content[i], node.Content[i+1]
		if keyNode.Kind != yaml.ScalarNode || keyNode.Tag != "!!str" {
			return nil, errors.New("execution.env keys must be strings")
		}
		key := strings.TrimSpace(keyNode.Value)
		if key == "" || strings.ContainsAny(key, "=\x00") {
			return nil, fmt.Errorf("execution.env key %q is invalid", keyNode.Value)
		}
		if _, duplicate := env[key]; duplicate {
			return nil, fmt.Errorf("execution.env has duplicate key %q", key)
		}
		if valueNode.Kind != yaml.ScalarNode {
			return nil, fmt.Errorf("execution.env.%s must be a scalar", key)
		}
		if valueNode.Tag == "!!null" {
			env[key] = ""
			continue
		}
		env[key] = valueNode.Value
	}
	return env, nil
}

// parseExecution decodes optional updater-wide execution settings.
func parseExecution(node *yaml.Node, doc *manifestDoc) error {
	fields, err := mappingFields(node, map[string]bool{
		"mode": true, "order": true, "requires_os": true, "shell": true,
		"continue_on_error": true, "error_lines": true, "env": true,
	})
	if err != nil {
		return fmt.Errorf("execution: %w", err)
	}
	if modeNode, ok := fields["mode"]; ok {
		mode, err := stringValue("execution.mode", modeNode)
		if err != nil {
			return err
		}
		if mode != modeSequential && mode != modeParallel {
			return fmt.Errorf("execution.mode %q is invalid (want sequential or parallel)", mode)
		}
		doc.mode = mode
	}
	if orderNode, ok := fields["order"]; ok {
		order, err := intField("execution.order", orderNode)
		if err != nil {
			return err
		}
		if order < 1 {
			return errors.New("execution.order must be a positive integer")
		}
		doc.order = order
	}
	if osNode, ok := fields["requires_os"]; ok {
		value, err := boolField("execution.requires_os", osNode)
		if err != nil {
			return err
		}
		doc.requiresOS = value
	}
	if shellNode, ok := fields["shell"]; ok {
		shell, err := stringValue("execution.shell", shellNode)
		if err != nil {
			return err
		}
		if shell != shellBashName && shell != shellLoginName {
			return fmt.Errorf("execution.shell %q is invalid (want bash or login)", shell)
		}
		doc.shell = shell
	}
	if continueNode, ok := fields["continue_on_error"]; ok {
		value, err := boolField("execution.continue_on_error", continueNode)
		if err != nil {
			return err
		}
		doc.continueOnError = value
	}
	if linesNode, ok := fields["error_lines"]; ok {
		lines, err := intField("execution.error_lines", linesNode)
		if err != nil {
			return err
		}
		if lines < 1 {
			return errors.New("execution.error_lines must be a positive integer")
		}
		doc.errorLines = lines
	}
	if envNode, ok := fields["env"]; ok {
		env, err := parseEnv(envNode)
		if err != nil {
			return err
		}
		doc.env = env
	}
	return nil
}

// parseStep decodes one update sequence entry.
func parseStep(index int, node *yaml.Node, external bool) (Step, error) {
	prefix := fmt.Sprintf("update[%d]", index)
	fields, err := mappingFields(node, map[string]bool{"run": true, "platforms": true, "prompt": true})
	if err != nil {
		return Step{}, fmt.Errorf("%s: %w", prefix, err)
	}
	run, ok := fields["run"]
	if !ok {
		return Step{}, fmt.Errorf("%s.run is required", prefix)
	}
	script, err := stringValue(prefix+".run", run)
	if err != nil {
		return Step{}, err
	}
	if strings.TrimSpace(script) == "" {
		return Step{}, fmt.Errorf("%s.run must not be empty", prefix)
	}
	step := Step{Run: script}
	if platformsNode, ok := fields["platforms"]; ok {
		if platformsNode.Kind != yaml.SequenceNode {
			return Step{}, fmt.Errorf("%s.platforms must be a list of strings", prefix)
		}
		for _, entry := range platformsNode.Content {
			platform, err := stringValue(prefix+".platforms", entry)
			if err != nil {
				return Step{}, err
			}
			platform = strings.TrimSpace(platform)
			if platform == "" {
				return Step{}, fmt.Errorf("%s.platforms entries must not be empty", prefix)
			}
			if !validPlatform[platform] {
				return Step{}, fmt.Errorf("%s.platforms entry %q is not a GOOS name", prefix, platform)
			}
			step.Platforms = append(step.Platforms, platform)
		}
	}
	if promptNode, ok := fields["prompt"]; ok {
		prompt, err := stringValue(prefix+".prompt", promptNode)
		if err != nil {
			return Step{}, err
		}
		switch prompt {
		case promptAuto:
			step.Prompt = PromptAuto
		case promptSudo:
			if external {
				return Step{}, fmt.Errorf("%s.prompt %q is only available to embedded manifests", prefix, prompt)
			}
			step.Prompt = PromptSudo
		case promptAskpass:
			if external {
				return Step{}, fmt.Errorf("%s.prompt %q is only available to embedded manifests", prefix, prompt)
			}
			step.Prompt = PromptAskpass
		default:
			return Step{}, fmt.Errorf("%s.prompt %q is invalid (want auto, sudo, or askpass)", prefix, prompt)
		}
	}
	return step, nil
}

// parseUpdate accepts either one Bash block or an ordered list of steps.
func parseUpdate(node *yaml.Node, external bool) ([]Step, error) {
	switch node.Kind {
	case yaml.ScalarNode:
		script, err := stringValue("update", node)
		if err != nil {
			return nil, err
		}
		if strings.TrimSpace(script) == "" {
			return nil, errors.New("update must not be empty")
		}
		return []Step{{Run: script}}, nil
	case yaml.SequenceNode:
		if len(node.Content) == 0 {
			return nil, errors.New("update list must contain at least one step")
		}
		steps := make([]Step, 0, len(node.Content))
		for index, item := range node.Content {
			step, err := parseStep(index, item, external)
			if err != nil {
				return nil, err
			}
			steps = append(steps, step)
		}
		return steps, nil
	default:
		return nil, errors.New("update must be a Bash script string or a list of steps")
	}
}

// parseManifestDocument validates fields, required values, and origin rules.
func parseManifestDocument(root *yaml.Node, external bool) (manifestDoc, error) {
	fields, err := mappingFields(root, map[string]bool{
		"version": true, "name": true, "description": true, "check": true, "update": true, "execution": true,
	})
	if err != nil {
		return manifestDoc{}, err
	}
	versionNode, ok := fields["version"]
	if !ok {
		return manifestDoc{}, errors.New("version is required")
	}
	version, err := intField("version", versionNode)
	if err != nil {
		return manifestDoc{}, err
	}
	if version != ManifestVersion {
		return manifestDoc{}, fmt.Errorf("unsupported manifest version %d, want %d", version, ManifestVersion)
	}
	doc := manifestDoc{
		continueOnError: true,
		errorLines:      defaultErrorLines,
		shell:           shellBashName,
		mode:            modeSequential,
	}
	if doc.name, err = requiredString(fields, "name"); err != nil {
		return manifestDoc{}, err
	}
	if doc.description, err = requiredString(fields, "description"); err != nil {
		return manifestDoc{}, err
	}
	if doc.check, err = requiredString(fields, "check"); err != nil {
		return manifestDoc{}, err
	}
	updateNode, ok := fields["update"]
	if !ok {
		return manifestDoc{}, errors.New("update is required")
	}
	if doc.steps, err = parseUpdate(updateNode, external); err != nil {
		return manifestDoc{}, err
	}
	if executionNode, ok := fields["execution"]; ok {
		if err := parseExecution(executionNode, &doc); err != nil {
			return manifestDoc{}, err
		}
	}
	return doc, nil
}

// parseManifest decodes and validates one YAML manifest into an updater.
func parseManifest(slug, path string, data []byte, external bool, dir string) (Updater, error) {
	root, err := decodeDocument(data)
	if err != nil {
		return Updater{}, fmt.Errorf("%s: %w", path, err)
	}
	doc, err := parseManifestDocument(root, external)
	if err != nil {
		return Updater{}, fmt.Errorf("%s: %w", path, err)
	}
	return buildUpdater(slug, doc, dir), nil
}

// Builtins loads and validates the embedded updater manifests.
func Builtins() ([]Updater, error) {
	entries, err := fs.ReadDir(builtinFS, "builtin")
	if err != nil {
		return nil, fmt.Errorf("read embedded manifests: %w", err)
	}
	updaters := make([]Updater, 0, len(entries))
	seen := make(map[string]string, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != manifestFileSuffix {
			continue
		}
		path := filepath.ToSlash(filepath.Join("builtin", entry.Name()))
		data, readErr := builtinFS.ReadFile(path)
		if readErr != nil {
			return nil, fmt.Errorf("read embedded manifest %s: %w", path, readErr)
		}
		slug := strings.ToLower(strings.TrimSuffix(entry.Name(), manifestFileSuffix))
		if !slugRE.MatchString(slug) {
			return nil, fmt.Errorf("embedded manifest %s: invalid slug %q", path, slug)
		}
		if previous, ok := seen[slug]; ok {
			return nil, fmt.Errorf("embedded manifest %s: duplicate slug %q (also %s)", path, slug, previous)
		}
		seen[slug] = path
		u, parseErr := parseManifest(slug, path, data, false, "")
		if parseErr != nil {
			return nil, parseErr
		}
		updaters = append(updaters, u)
	}
	sortUpdaters(updaters)
	return updaters, nil
}

// LoadDir loads and validates external manifests from dir. The directory path
// is resolved relative to the current working directory.
func LoadDir(dir string) ([]Updater, error) {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("resolve plugin directory %q: %w", dir, err)
	}
	entries, err := os.ReadDir(absDir)
	if err != nil {
		return nil, fmt.Errorf("read plugin directory %q: %w", absDir, err)
	}
	updaters := make([]Updater, 0, len(entries))
	seen := make(map[string]string, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != manifestFileSuffix {
			continue
		}
		path := filepath.Join(absDir, entry.Name())
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return nil, fmt.Errorf("read manifest %s: %w", path, readErr)
		}
		slug := strings.ToLower(strings.TrimSuffix(entry.Name(), manifestFileSuffix))
		if !slugRE.MatchString(slug) {
			return nil, fmt.Errorf("manifest %s: invalid slug %q", path, slug)
		}
		if previous, ok := seen[slug]; ok {
			return nil, fmt.Errorf("manifest %s: duplicate slug %q (also %s)", path, slug, previous)
		}
		seen[slug] = path
		u, parseErr := parseManifest(slug, path, data, true, absDir)
		if parseErr != nil {
			return nil, parseErr
		}
		updaters = append(updaters, u)
	}
	sortUpdaters(updaters)
	return updaters, nil
}

// Load returns the embedded updater manifests plus optional external manifests
// from pluginDir. Empty pluginDir skips external discovery. Duplicate slugs
// across both sources are rejected before any script runs.
func Load(pluginDir string) ([]Updater, error) {
	updaters, err := Builtins()
	if err != nil {
		return nil, err
	}
	if pluginDir == "" {
		return updaters, nil
	}
	external, err := LoadDir(pluginDir)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]string, len(updaters)+len(external))
	for _, u := range updaters {
		seen[u.Label] = "built-in"
	}
	for _, u := range external {
		if previous, ok := seen[u.Label]; ok {
			return nil, fmt.Errorf("plugin %q conflicts with %s manifest of the same slug", u.Label, previous)
		}
		seen[u.Label] = u.Dir
	}
	updaters = append(updaters, external...)
	sortUpdaters(updaters)
	return updaters, nil
}
