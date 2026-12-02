package execx

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/term"
)

type envMode int

type pipeMode int

const (
	envInherit envMode = iota
	envOnly
	envAppend
)

const (
	pipeStrict pipeMode = iota
	pipeBestEffort
)

// Command constructs a new command without executing it.
// @group Construction
//
// Example: command
//
//	cmd := execx.Command("printf", "hello")
//	out, _ := cmd.Output()
//	fmt.Print(out)
//	// hello
func Command(name string, args ...string) *Cmd {
	cmd := &Cmd{
		name:     name,
		args:     append([]string{}, args...),
		envMode:  envInherit,
		pipeMode: pipeStrict,
	}
	cmd.root = cmd
	return cmd
}

// Cmd represents a single command invocation or a pipeline stage. Cmd is mutable
// and must not be configured or executed concurrently.
type Cmd struct {
	name string
	args []string

	env       map[string]string
	envMode   envMode
	ctx       context.Context
	ctxParent context.Context
	cancel    context.CancelFunc
	dir       string

	stdin io.Reader

	onStdout func(string)
	onStderr func(string)
	stdoutW  io.Writer
	stderrW  io.Writer

	sysProcAttr *syscall.SysProcAttr
	onExecCmd   func(*exec.Cmd)
	usePTY      bool

	next     *Cmd
	root     *Cmd
	pipeMode pipeMode

	shadowPrint  bool
	shadowConfig shadowConfig
}

// Arg appends arguments to the command.
// @group Arguments
//
// Example: add args
//
//	cmd := execx.Command("printf").Arg("hello")
//	out, _ := cmd.Output()
//	fmt.Print(out)
//	// hello
func (c *Cmd) Arg(values ...any) *Cmd {
	for _, value := range values {
		switch v := value.(type) {
		case string:
			c.args = append(c.args, v)
		case []string:
			c.args = append(c.args, v...)
		case map[string]string:
			keys := make([]string, 0, len(v))
			for key := range v {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			for _, key := range keys {
				c.args = append(c.args, key, v[key])
			}
		default:
			c.args = append(c.args, fmt.Sprint(v))
		}
	}
	return c
}

// Env adds environment variables to the command.
// @group Environment
//
// Example: set env
//
//	cmd := execx.Command("go", "env", "GOOS").Env("MODE=prod")
//	fmt.Println(strings.Contains(strings.Join(cmd.EnvList(), ","), "MODE=prod"))
//	// #bool true
func (c *Cmd) Env(values ...any) *Cmd {
	if c.env == nil {
		c.env = map[string]string{}
	}
	for _, value := range values {
		switch v := value.(type) {
		case string:
			key, val, _ := strings.Cut(v, "=")
			c.env[key] = val
		case []string:
			for _, entry := range v {
				key, val, _ := strings.Cut(entry, "=")
				c.env[key] = val
			}
		case map[string]string:
			for key, val := range v {
				c.env[key] = val
			}
		default:
			key, val, _ := strings.Cut(fmt.Sprint(v), "=")
			c.env[key] = val
		}
	}
	return c
}

// EnvInherit restores default environment inheritance.
// @group Environment
//
// Example: inherit env
//
//	cmd := execx.Command("go", "env", "GOOS").EnvInherit()
//	fmt.Println(len(cmd.EnvList()) > 0)
//	// #bool true
func (c *Cmd) EnvInherit() *Cmd {
	c.envMode = envInherit
	return c
}

// EnvOnly ignores the parent environment.
// @group Environment
//
// Example: replace env
//
//	cmd := execx.Command("go", "env", "GOOS").EnvOnly(map[string]string{"A": "1"})
//	fmt.Println(strings.Join(cmd.EnvList(), ","))
//	// #string A=1
func (c *Cmd) EnvOnly(values map[string]string) *Cmd {
	c.envMode = envOnly
	c.env = map[string]string{}
	for key, val := range values {
		c.env[key] = val
	}
	return c
}

// EnvAppend merges variables into the inherited environment.
// @group Environment
//
// Example: append env
//
//	cmd := execx.Command("go", "env", "GOOS").EnvAppend(map[string]string{"A": "1"})
//	fmt.Println(strings.Contains(strings.Join(cmd.EnvList(), ","), "A=1"))
//	// #bool true
func (c *Cmd) EnvAppend(values map[string]string) *Cmd {
	c.envMode = envAppend
	if c.env == nil {
		c.env = map[string]string{}
	}
	for key, val := range values {
		c.env[key] = val
	}
	return c
}

// Dir sets the working directory.
// @group WorkingDir
//
// Example: change dir
//
//	dir := os.TempDir()
//	out, _ := execx.Command("pwd").
//		Dir(dir).
//		OutputTrimmed()
//	fmt.Println(out == dir)
//	// #bool true
func (c *Cmd) Dir(path string) *Cmd {
	c.dir = path
	return c
}

// WithContext binds the command to a context. A nil context is normalized to
// context.Background when execution begins.
// @group Context
//
// Example: with context
//
//	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
//	defer cancel()
//	res, _ := execx.Command("go", "env", "GOOS").WithContext(ctx).Run()
//	fmt.Println(res.ExitCode == 0)
//	// #bool true
func (c *Cmd) WithContext(ctx context.Context) *Cmd {
	if c.cancel != nil {
		c.cancel()
		c.cancel = nil
	}
	c.ctx = ctx
	c.ctxParent = nil
	return c
}

// WithTimeout binds the command to a timeout. Replacing a timeout retains the
// context previously supplied through WithContext as its parent.
// @group Context
//
// Example: with timeout
//
//	res, _ := execx.Command("go", "env", "GOOS").WithTimeout(2 * time.Second).Run()
//	fmt.Println(res.ExitCode == 0)
//	// #bool true
func (c *Cmd) WithTimeout(d time.Duration) *Cmd {
	parent := c.baseContext()
	if c.cancel != nil {
		c.cancel()
		c.cancel = nil
	}
	c.ctxParent = parent
	c.ctx, c.cancel = context.WithTimeout(parent, d)
	return c
}

// WithDeadline binds the command to a deadline. Replacing a deadline retains the
// context previously supplied through WithContext as its parent.
// @group Context
//
// Example: with deadline
//
//	res, _ := execx.Command("go", "env", "GOOS").WithDeadline(time.Now().Add(2 * time.Second)).Run()
//	fmt.Println(res.ExitCode == 0)
//	// #bool true
func (c *Cmd) WithDeadline(t time.Time) *Cmd {
	parent := c.baseContext()
	if c.cancel != nil {
		c.cancel()
		c.cancel = nil
	}
	c.ctxParent = parent
	c.ctx, c.cancel = context.WithDeadline(parent, t)
	return c
}

// StdinString sets stdin from a string.
// @group Input
//
// Example: stdin string
//
//	out, _ := execx.Command("cat").
//		StdinString("hi").
//		Output()
//	fmt.Println(out)
//	// #string hi
func (c *Cmd) StdinString(input string) *Cmd {
	c.stdin = strings.NewReader(input)
	return c
}

// StdinBytes sets stdin from a copy of bytes so later caller mutation cannot
// change the command input.
// @group Input
//
// Example: stdin bytes
//
//	out, _ := execx.Command("cat").
//		StdinBytes([]byte("hi")).
//		Output()
//	fmt.Println(out)
//	// #string hi
func (c *Cmd) StdinBytes(input []byte) *Cmd {
	c.stdin = bytes.NewReader(append([]byte(nil), input...))
	return c
}

// StdinReader sets stdin from an io.Reader.
// @group Input
//
// Example: stdin reader
//
//	out, _ := execx.Command("cat").
//		StdinReader(strings.NewReader("hi")).
//		Output()
//	fmt.Println(out)
//	// #string hi
func (c *Cmd) StdinReader(reader io.Reader) *Cmd {
	c.stdin = reader
	return c
}

// StdinFile sets stdin from a file.
// @group Input
//
// Example: stdin file
//
//	file, _ := os.CreateTemp("", "execx-stdin")
//	_, _ = file.WriteString("hi")
//	_, _ = file.Seek(0, 0)
//	out, _ := execx.Command("cat").
//		StdinFile(file).
//		Output()
//	fmt.Println(out)
//	// #string hi
func (c *Cmd) StdinFile(file *os.File) *Cmd {
	c.stdin = file
	return c
}

// OnStdout registers a line callback for stdout. The final unterminated line is
// delivered after the process exits. Output callbacks and writers are serialized
// across one pipeline.
// @group Streaming
//
// Example: stdout lines
//
//	_, _ = execx.Command("printf", "hi\n").
//		OnStdout(func(line string) { fmt.Println(line) }).
//		Run()
//	// hi
func (c *Cmd) OnStdout(fn func(string)) *Cmd {
	c.onStdout = fn
	return c
}

// OnStderr registers a line callback for stderr. The final unterminated line is
// delivered after the process exits. Output callbacks and writers are serialized
// across one pipeline.
// @group Streaming
//
// Example: stderr lines
//
//	_, err := execx.Command("go", "env", "-badflag").
//		OnStderr(func(line string) {
//			fmt.Println(line)
//		}).
//		Run()
//	fmt.Println(err == nil)
//	// flag provided but not defined: -badflag
//	// usage: go env [-json] [-changed] [-u] [-w] [var ...]
//	// Run 'go help env' for details.
//	// false
func (c *Cmd) OnStderr(fn func(string)) *Cmd {
	c.onStderr = fn
	return c
}

// StdoutWriter sets a raw writer for stdout.
// @group Streaming
//
// When the writer is a terminal and no line callbacks or combined output are enabled,
// execx passes stdout through directly and does not buffer it for results.
// Writer failures are returned as ErrExec after already received bytes are captured.
//
// Example: stdout writer
//
//	var out strings.Builder
//	_, _ = execx.Command("printf", "hello").
//		StdoutWriter(&out).
//		Run()
//	fmt.Print(out.String())
//	// hello
func (c *Cmd) StdoutWriter(w io.Writer) *Cmd {
	c.stdoutW = w
	return c
}

// StderrWriter sets a raw writer for stderr.
// @group Streaming
//
// When the writer is a terminal and no line callbacks or combined output are enabled,
// execx passes stderr through directly and does not buffer it for results.
// Writer failures are returned as ErrExec after already received bytes are captured.
//
// Example: stderr writer
//
//	var out strings.Builder
//	_, err := execx.Command("go", "env", "-badflag").
//		StderrWriter(&out).
//		Run()
//	fmt.Print(out.String())
//	fmt.Println(err == nil)
//	// flag provided but not defined: -badflag
//	// usage: go env [-json] [-changed] [-u] [-w] [var ...]
//	// Run 'go help env' for details.
//	// false
func (c *Cmd) StderrWriter(w io.Writer) *Cmd {
	c.stderrW = w
	return c
}

// WithPTY attaches stdout/stderr to a pseudo-terminal.
// @group Streaming
//
// When enabled, stdout and stderr are merged into a single stream. OnStdout and
// OnStderr both receive the same lines, and Result.Stderr remains empty.
// Platforms without PTY support return an error when the command runs.
//
// Example: with pty
//
//	_, _ = execx.Command("printf", "hi").
//		WithPTY().
//		OnStdout(func(line string) { fmt.Println(line) }).
//		Run()
//	// hi
func (c *Cmd) WithPTY() *Cmd {
	c.rootCmd().usePTY = true
	return c
}

// OnExecCmd registers a callback to mutate the underlying exec.Cmd before execx
// attaches its stdin, output capture, and pipeline wiring. Use it for fields such
// as SysProcAttr; execx owns Stdin, Stdout, and Stderr during execution.
// @group Execution
//
// Example: exec cmd
//
//	_, _ = execx.Command("printf", "hi").
//		OnExecCmd(func(cmd *exec.Cmd) {
//			cmd.SysProcAttr = &syscall.SysProcAttr{}
//		}).
//		Run()
func (c *Cmd) OnExecCmd(fn func(*exec.Cmd)) *Cmd {
	c.onExecCmd = fn
	return c
}

// Pipe appends a new command to the pipeline. Pipelines run on all platforms.
// Configuration called on the returned Cmd applies to the new stage; configure
// the current stage before Pipe when it needs different environment, context, or I/O.
// @group Pipelining
//
// Example: pipe
//
//	out, _ := execx.Command("printf", "go").
//		Pipe("tr", "a-z", "A-Z").
//		OutputTrimmed()
//	fmt.Println(out)
//	// #string GO
func (c *Cmd) Pipe(name string, args ...string) *Cmd {
	root := c.rootCmd()
	next := &Cmd{
		name:     name,
		args:     append([]string{}, args...),
		envMode:  envInherit,
		pipeMode: root.pipeMode,
		root:     root,
	}
	last := root
	for last.next != nil {
		last = last.next
	}
	last.next = next
	return next
}

// PipeStrict selects the first stage with an execution error or non-zero exit as
// the primary result. Every stage is still started concurrently.
// @group Pipelining
//
// Example: strict
//
//	res, _ := execx.Command("false").
//		Pipe("printf", "ok").
//		PipeStrict().
//		Run()
//	fmt.Println(res.ExitCode != 0)
//	// #bool true
func (c *Cmd) PipeStrict() *Cmd {
	c.rootCmd().pipeMode = pipeStrict
	return c
}

// PipeBestEffort selects the last stage as the primary result while surfacing the
// first execution error. Every stage is started concurrently.
// @group Pipelining
//
// Example: best effort
//
//	res, _ := execx.Command("false").
//		Pipe("printf", "ok").
//		PipeBestEffort().
//		Run()
//	fmt.Print(res.Stdout)
//	// ok
func (c *Cmd) PipeBestEffort() *Cmd {
	c.rootCmd().pipeMode = pipeBestEffort
	return c
}

// Args returns the argv slice used for execution.
// @group Debugging
//
// Example: args
//
//	cmd := execx.Command("go", "env", "GOOS")
//	fmt.Println(strings.Join(cmd.Args(), " "))
//	// #string go env GOOS
func (c *Cmd) Args() []string {
	args := make([]string, 0, len(c.args)+1)
	args = append(args, c.name)
	args = append(args, c.args...)
	return args
}

// EnvList returns the environment list for execution.
// @group Environment
//
// Example: env list
//
//	cmd := execx.Command("go", "env", "GOOS").EnvOnly(map[string]string{"A": "1"})
//	fmt.Println(strings.Join(cmd.EnvList(), ","))
//	// #string A=1
func (c *Cmd) EnvList() []string {
	return buildEnv(c.envMode, c.env)
}

// String returns a human-readable representation of the command.
// @group Debugging
//
// Example: string
//
//	cmd := execx.Command("echo", "hello world", "it's")
//	fmt.Println(cmd.String())
//	// #string echo "hello world" it's
func (c *Cmd) String() string {
	parts := make([]string, 0, len(c.args)+1)
	parts = append(parts, c.name)
	for _, arg := range c.args {
		if strings.ContainsAny(arg, " \t\n\r") {
			parts = append(parts, strconv.Quote(arg))
			continue
		}
		parts = append(parts, arg)
	}
	return strings.Join(parts, " ")
}

// ShellEscaped returns a shell-escaped string for logging only.
// @group Debugging
//
// Example: shell escaped
//
//	cmd := execx.Command("echo", "hello world", "it's")
//	fmt.Println(cmd.ShellEscaped())
//	// #string echo 'hello world' "it's"
func (c *Cmd) ShellEscaped() string {
	parts := make([]string, 0, len(c.args)+1)
	parts = append(parts, shellEscape(c.name))
	for _, arg := range c.args {
		parts = append(parts, shellEscape(arg))
	}
	return strings.Join(parts, " ")
}

// ShadowPrint configures shadow printing for this command chain.
// @group Shadow Print
//
// Example: shadow print
//
//	_, _ = execx.Command("bash", "-c", `echo "hello world"`).
//		ShadowPrint().
//		OnStdout(func(line string) { fmt.Println(line) }).
//		Run()
//	// execx > bash -c 'echo "hello world"'
//	//
//	// hello world
//	//
//	// execx > bash -c 'echo "hello world"' (1ms)
//
// Example: shadow print options
//
//	mask := func(cmd string) string {
//		return strings.ReplaceAll(cmd, "token", "***")
//	}
//	formatter := func(ev execx.ShadowEvent) string {
//		return fmt.Sprintf("shadow: %s %s", ev.Phase, ev.Command)
//	}
//	_, _ = execx.Command("bash", "-c", `echo "hello world"`).
//		ShadowPrint(
//			execx.WithPrefix("execx"),
//			execx.WithMask(mask),
//			execx.WithFormatter(formatter),
//		).
//		OnStdout(func(line string) { fmt.Println(line) }).
//		Run()
//	// shadow: before bash -c 'echo "hello world"'
//	// hello world
//	// shadow: after bash -c 'echo "hello world"'
func (c *Cmd) ShadowPrint(opts ...ShadowOption) *Cmd {
	root := c.rootCmd()
	root.shadowConfig = defaultShadowConfig()
	for _, opt := range opts {
		opt(&root.shadowConfig)
	}
	root.shadowPrint = true
	return c
}

// ShadowOff disables shadow printing for this command chain, preserving configuration.
// @group Shadow Print
//
// Example: shadow off
//
//	_, _ = execx.Command("printf", "hi").ShadowPrint().ShadowOff().Run()
func (c *Cmd) ShadowOff() *Cmd {
	root := c.rootCmd()
	root.shadowPrint = false
	return c
}

// ShadowOn enables shadow printing using the previously configured options.
// @group Shadow Print
//
// Example: shadow on
//
//	cmd := execx.Command("printf", "hi").
//		ShadowPrint(execx.WithPrefix("run"))
//	cmd.ShadowOff()
//	_, _ = cmd.ShadowOn().Run()
//	// run > printf hi
//	// run > printf hi (1ms)
func (c *Cmd) ShadowOn() *Cmd {
	root := c.rootCmd()
	if root.shadowConfig.prefix == "" {
		root.shadowConfig = defaultShadowConfig()
	}
	root.shadowPrint = true
	return c
}

// WithPrefix sets the shadow print prefix.
// @group Shadow Print
//
// Example: shadow prefix
//
//	_, _ = execx.Command("printf", "hi").ShadowPrint(execx.WithPrefix("run")).Run()
//	// run > printf hi
//	// run > printf hi (1ms)
func WithPrefix(prefix string) ShadowOption {
	return func(cfg *shadowConfig) {
		cfg.prefix = prefix
	}
}

// WithMask applies a masker to the shadow-printed command string.
// @group Shadow Print
//
// Example: shadow mask
//
//	mask := func(cmd string) string {
//		return strings.ReplaceAll(cmd, "secret", "***")
//	}
//	_, _ = execx.Command("printf", "secret").ShadowPrint(execx.WithMask(mask)).Run()
//	// execx > printf ***
//	// execx > printf *** (1ms)
func WithMask(fn func(string) string) ShadowOption {
	return func(cfg *shadowConfig) {
		cfg.mask = fn
	}
}

// WithFormatter sets a formatter for ShadowPrint output.
// @group Shadow Print
//
// Example: shadow formatter
//
//	formatter := func(ev execx.ShadowEvent) string {
//		return fmt.Sprintf("shadow: %s %s", ev.Phase, ev.Command)
//	}
//	_, _ = execx.Command("printf", "hi").ShadowPrint(execx.WithFormatter(formatter)).Run()
//	// shadow: before printf hi
//	// shadow: after printf hi
func WithFormatter(fn func(ShadowEvent) string) ShadowOption {
	return func(cfg *shadowConfig) {
		cfg.formatter = fn
	}
}

// Run executes the command and returns the result and any execution error. A
// non-zero exit code is represented in Result and does not itself produce an error.
// @group Execution
//
// Example: run
//
//	res, _ := execx.Command("go", "env", "GOOS").Run()
//	fmt.Println(res.ExitCode == 0)
//	// #bool true
func (c *Cmd) Run() (Result, error) {
	if err := c.validatePTY(); err != nil {
		return Result{Err: err, ExitCode: -1}, err
	}
	shadow := c.shadowPrintStart(false)
	pipe := c.newPipeline(false, shadow)
	pipe.start()
	pipe.wait()
	result, _ := pipe.primaryResult(c.rootCmd().pipeMode)
	shadow.finish()
	return result, result.Err
}

// Output executes the command and returns stdout and any error.
// @group Execution
//
// Example: output
//
//	out, _ := execx.Command("printf", "hello").Output()
//	fmt.Print(out)
//	// hello
func (c *Cmd) Output() (string, error) {
	result, err := c.Run()
	return result.Stdout, err
}

// OutputBytes executes the command and returns stdout bytes and any error.
// @group Execution
//
// Example: output bytes
//
//	out, _ := execx.Command("printf", "hello").OutputBytes()
//	fmt.Println(string(out))
//	// hello
func (c *Cmd) OutputBytes() ([]byte, error) {
	result, err := c.Run()
	return []byte(result.Stdout), err
}

// OutputTrimmed executes the command and returns trimmed stdout and any error.
// @group Execution
//
// Example: output trimmed
//
//	out, err := execx.Command("printf", "hello\n").OutputTrimmed()
//	if err != nil {
//		panic(err)
//	}
//	fmt.Println(out)
//	// hello
func (c *Cmd) OutputTrimmed() (string, error) {
	result, err := c.Run()
	return strings.TrimSpace(result.Stdout), err
}

// CombinedOutput executes the command and returns stdout and stderr in observed
// chunk order plus any execution error. Exact byte interleaving between the two
// operating-system streams is inherently scheduler-dependent.
// @group Execution
//
// Example: combined output
//
//	out, err := execx.Command("go", "env", "-badflag").CombinedOutput()
//	fmt.Print(out)
//	fmt.Println(err == nil)
//	// flag provided but not defined: -badflag
//	// usage: go env [-json] [-changed] [-u] [-w] [var ...]
//	// Run 'go help env' for details.
//	// false
func (c *Cmd) CombinedOutput() (string, error) {
	if err := c.validatePTY(); err != nil {
		return "", err
	}
	shadow := c.shadowPrintStart(false)
	pipe := c.newPipeline(true, shadow)
	pipe.start()
	pipe.wait()
	result, combined := pipe.primaryResult(c.rootCmd().pipeMode)
	shadow.finish()
	return combined, result.Err
}

// PipelineResults executes the command and returns per-stage results and the first
// execution error. Non-zero exit codes remain data in their corresponding Result.
// @group Pipelining
//
// Example: pipeline results
//
//	results, _ := execx.Command("printf", "go").
//		Pipe("tr", "a-z", "A-Z").
//		PipelineResults()
//	fmt.Printf("%+v", results)
//	// [
//	//	{Stdout:go Stderr: ExitCode:0 Err:<nil> Duration:6.367208ms signal:<nil>}
//	//	{Stdout:GO Stderr: ExitCode:0 Err:<nil> Duration:4.976291ms signal:<nil>}
//	// ]
func (c *Cmd) PipelineResults() ([]Result, error) {
	if err := c.validatePTY(); err != nil {
		return nil, err
	}
	shadow := c.shadowPrintStart(false)
	pipe := c.newPipeline(false, shadow)
	pipe.start()
	pipe.wait()
	results := pipe.results()
	shadow.finish()
	return results, firstResultErr(results)
}

// Start executes the command asynchronously. Startup still completes synchronously,
// so a returned Process represents either a fully started pipeline or a completed error.
// @group Execution
//
// Example: start
//
//	proc := execx.Command("go", "env", "GOOS").Start()
//	res, _ := proc.Wait()
//	fmt.Println(res.ExitCode == 0)
//	// #bool true
func (c *Cmd) Start() *Process {
	if err := c.validatePTY(); err != nil {
		proc := &Process{done: make(chan struct{})}
		proc.finish(Result{Err: err, ExitCode: -1})
		return proc
	}
	shadow := c.shadowPrintStart(true)
	pipe := c.newPipeline(false, shadow)
	pipe.start()

	proc := &Process{
		pipeline: pipe,
		mode:     c.rootCmd().pipeMode,
		done:     make(chan struct{}),
		shadow:   shadow,
	}
	go func() {
		pipe.wait()
		result, _ := pipe.primaryResult(proc.mode)
		proc.finish(result)
	}()
	return proc
}

// ctxOrBackground normalizes an omitted context at the os/exec boundary.
func (c *Cmd) ctxOrBackground() context.Context {
	if c.ctx == nil {
		return context.Background()
	}
	return c.ctx
}

// baseContext keeps replacement timeouts attached to the context that originally owned them.
func (c *Cmd) baseContext() context.Context {
	if c.cancel != nil && c.ctxParent != nil {
		return c.ctxParent
	}
	if c.ctx != nil {
		return c.ctx
	}
	return context.Background()
}

// rootCmd resolves chain-wide options without requiring callers to retain the first stage.
func (c *Cmd) rootCmd() *Cmd {
	if c.root != nil {
		return c.root
	}
	return c
}

// execCmd creates a fresh standard-library command for one execution attempt.
func (c *Cmd) execCmd() *exec.Cmd {
	cmd := exec.CommandContext(c.ctxOrBackground(), c.name, c.args...)
	if c.dir != "" {
		cmd.Dir = c.dir
	}
	cmd.Env = buildEnv(c.envMode, c.env)
	if c.sysProcAttr != nil {
		cmd.SysProcAttr = c.sysProcAttr
	}
	if c.onExecCmd != nil {
		c.onExecCmd(cmd)
	}
	return cmd
}

var isTerminalFunc = term.IsTerminal
var openPTYFunc = openPTY
var ptyCheckFunc = ptyCheck

// isTerminalWriter identifies direct file-backed terminal output eligible for passthrough.
func isTerminalWriter(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	return isTerminalFunc(int(f.Fd()))
}

// validatePTY rejects unsupported combinations before any subprocess starts.
func (c *Cmd) validatePTY() error {
	root := c.rootCmd()
	if !root.usePTY {
		return nil
	}
	if root.next != nil {
		return errors.New("execx: WithPTY is not supported with pipelines")
	}
	if err := ptyCheckFunc(); err != nil {
		return err
	}
	return nil
}

// stdoutWriter preserves the original helper boundary for focused writer tests.
func (c *Cmd) stdoutWriter(buf *bytes.Buffer, withCombined bool, combined *bytes.Buffer, shadow *shadowContext) io.Writer {
	out, _ := c.stdoutWriterWithFlush(buf, withCombined, combined, shadow)
	return out
}

// stdoutWriterWithFlush builds stdout fan-out and retains the callback's final-line flush.
func (c *Cmd) stdoutWriterWithFlush(buf *bytes.Buffer, withCombined bool, combined io.Writer, shadow *shadowContext) (io.Writer, func()) {
	if c.stdoutW != nil && c.onStdout == nil && !withCombined {
		if isTerminalWriter(c.stdoutW) {
			return c.stdoutW, nil
		}
	}
	writers := []io.Writer{buf}
	if withCombined {
		writers = append(writers, combined)
	}
	if c.stdoutW != nil {
		writers = append(writers, c.stdoutW)
	}
	var flush func()
	if c.onStdout != nil {
		lines := &lineWriter{onLine: c.onStdout}
		writers = append(writers, lines)
		flush = lines.Flush
	}
	var out io.Writer = buf
	if len(writers) > 1 {
		out = io.MultiWriter(writers...)
	}
	return wrapShadowWriter(out, shadow), flush
}

// stderrWriter preserves the original helper boundary for focused writer tests.
func (c *Cmd) stderrWriter(buf *bytes.Buffer, withCombined bool, combined *bytes.Buffer, shadow *shadowContext) io.Writer {
	out, _ := c.stderrWriterWithFlush(buf, withCombined, combined, shadow)
	return out
}

// stderrWriterWithFlush builds stderr fan-out and retains the callback's final-line flush.
func (c *Cmd) stderrWriterWithFlush(buf *bytes.Buffer, withCombined bool, combined io.Writer, shadow *shadowContext) (io.Writer, func()) {
	if c.stderrW != nil && c.onStderr == nil && !withCombined {
		if isTerminalWriter(c.stderrW) {
			return c.stderrW, nil
		}
	}
	writers := []io.Writer{buf}
	if withCombined {
		writers = append(writers, combined)
	}
	if c.stderrW != nil {
		writers = append(writers, c.stderrW)
	}
	var flush func()
	if c.onStderr != nil {
		lines := &lineWriter{onLine: c.onStderr}
		writers = append(writers, lines)
		flush = lines.Flush
	}
	var out io.Writer = buf
	if len(writers) > 1 {
		out = io.MultiWriter(writers...)
	}
	return wrapShadowWriter(out, shadow), flush
}

// ptyWriterWithFlush builds merged PTY fan-out and retains the callback's final-line flush.
func (c *Cmd) ptyWriterWithFlush(buf *bytes.Buffer, withCombined bool, combined io.Writer, shadow *shadowContext) (io.Writer, func()) {
	writers := []io.Writer{buf}
	if withCombined {
		writers = append(writers, combined)
	}
	if c.stdoutW != nil {
		writers = append(writers, c.stdoutW)
	}
	if c.stderrW != nil && !sameWriter(c.stderrW, c.stdoutW) {
		writers = append(writers, c.stderrW)
	}
	var flush func()
	if c.onStdout != nil || c.onStderr != nil {
		lines := &ptyLineWriter{onStdout: c.onStdout, onStderr: c.onStderr}
		writers = append(writers, lines)
		flush = lines.Flush
	}
	var out io.Writer = buf
	if len(writers) > 1 {
		out = io.MultiWriter(writers...)
	}
	return wrapShadowWriter(out, shadow), flush
}

// sameWriter avoids interface-comparison panics for writer implementations with non-comparable values.
func sameWriter(left io.Writer, right io.Writer) bool {
	if left == nil || right == nil {
		return left == nil && right == nil
	}
	leftType := reflect.TypeOf(left)
	if leftType != reflect.TypeOf(right) || !leftType.Comparable() {
		return false
	}
	return left == right
}

type lineWriter struct {
	onLine func(string)
	buf    bytes.Buffer
}

// Write buffers output and emits completed lines to the callback.
func (l *lineWriter) Write(p []byte) (int, error) {
	if l.onLine == nil {
		return len(p), nil
	}
	for _, b := range p {
		if b == '\n' {
			line := l.buf.String()
			l.buf.Reset()
			line = strings.TrimSuffix(line, "\r")
			l.onLine(line)
			continue
		}
		_ = l.buf.WriteByte(b)
	}
	return len(p), nil
}

// Flush emits a final unterminated line after the command closes its output stream.
func (l *lineWriter) Flush() {
	if l.onLine == nil || l.buf.Len() == 0 {
		return
	}
	line := strings.TrimSuffix(l.buf.String(), "\r")
	l.buf.Reset()
	l.onLine(line)
}

type ptyLineWriter struct {
	onStdout func(string)
	onStderr func(string)
	buf      bytes.Buffer
}

// Write buffers output and emits completed lines to stdout/stderr callbacks.
func (l *ptyLineWriter) Write(p []byte) (int, error) {
	if l.onStdout == nil && l.onStderr == nil {
		return len(p), nil
	}
	for _, b := range p {
		if b == '\n' {
			line := l.buf.String()
			l.buf.Reset()
			line = strings.TrimSuffix(line, "\r")
			if l.onStdout != nil {
				l.onStdout(line)
			}
			if l.onStderr != nil {
				l.onStderr(line)
			}
			continue
		}
		_ = l.buf.WriteByte(b)
	}
	return len(p), nil
}

// Flush emits a final unterminated PTY line to both configured callbacks.
func (l *ptyLineWriter) Flush() {
	if l.buf.Len() == 0 {
		return
	}
	line := strings.TrimSuffix(l.buf.String(), "\r")
	l.buf.Reset()
	if l.onStdout != nil {
		l.onStdout(line)
	}
	if l.onStderr != nil {
		l.onStderr(line)
	}
}

// buildEnv sorts the merged environment so inspection and execution use deterministic input.
func buildEnv(mode envMode, env map[string]string) []string {
	merged := map[string]string{}
	if mode != envOnly {
		for _, entry := range os.Environ() {
			key, val, _ := strings.Cut(entry, "=")
			merged[key] = val
		}
	}
	for key, val := range env {
		merged[key] = val
	}
	keys := make([]string, 0, len(merged))
	for key := range merged {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	list := make([]string, 0, len(keys))
	for _, key := range keys {
		list = append(list, key+"="+merged[key])
	}
	return list
}

// firstResultErr preserves stage order when reporting pipeline execution errors.
func firstResultErr(results []Result) error {
	for _, res := range results {
		if res.Err != nil {
			return res.Err
		}
	}
	return nil
}

var shellEscapePattern = regexp.MustCompile(`[^\w@%+=:,./-]`)

// shellEscape produces a POSIX-oriented display form that is never used for execution.
func shellEscape(arg string) string {
	if arg == "" {
		return "''"
	}
	if shellEscapePattern.MatchString(arg) {
		if strings.Contains(arg, "'") && !strings.ContainsAny(arg, "\\\"$`\n\r\t") {
			return `"` + arg + `"`
		}
		return "'" + strings.ReplaceAll(arg, "'", "'\"'\"'") + "'"
	}
	return arg
}

type shadowContext struct {
	cmd   *Cmd
	start time.Time
	async bool

	spacing                    bool
	outputSeen                 bool
	lastOutputEndedWithNewline bool
	mu                         sync.Mutex
}

// ShadowPhase describes whether the shadow print is before or after execution.
type ShadowPhase string

const (
	// ShadowBefore labels the pre-execution shadow print.
	ShadowBefore ShadowPhase = "before"
	// ShadowAfter labels the post-execution shadow print.
	ShadowAfter ShadowPhase = "after"
)

// ShadowEvent captures details for ShadowPrint formatting.
type ShadowEvent struct {
	// Command contains the display command after masking.
	Command string
	// RawCommand contains the unmasked display command and may include secrets.
	RawCommand string
	// Phase distinguishes output before execution from output after completion.
	Phase ShadowPhase
	// Duration contains elapsed execution time for ShadowAfter events.
	Duration time.Duration
	// Async reports whether execution was started through Start.
	Async bool
}

// ShadowOption configures ShadowPrint behavior.
type ShadowOption func(*shadowConfig)

type shadowConfig struct {
	prefix    string
	mask      func(string) string
	formatter func(ShadowEvent) string
}

// defaultShadowConfig centralizes presentation defaults for first-time and resumed shadow output.
func defaultShadowConfig() shadowConfig {
	return shadowConfig{prefix: "execx"}
}

// shadowPrintStart snapshots timing and formatting state before execution begins.
func (c *Cmd) shadowPrintStart(async bool) *shadowContext {
	root := c.rootCmd()
	if root == nil || !root.shadowPrint {
		return nil
	}
	ctx := &shadowContext{
		cmd:   root,
		start: time.Now(),
		async: async,
	}
	if root.shadowConfig.formatter == nil {
		ctx.spacing = true
	}
	shadowPrintLine(root, ShadowBefore, 0, async)
	return ctx
}

// shadowCommand renders every stage because shadow output describes the whole pipeline.
func (c *Cmd) shadowCommand() string {
	root := c.rootCmd()
	parts := []string{}
	for stage := root; stage != nil; stage = stage.next {
		parts = append(parts, stage.ShellEscaped())
	}
	return strings.Join(parts, " | ")
}

// finish preserves visual separation before printing the terminal shadow event.
func (s *shadowContext) finish() {
	if s == nil || s.cmd == nil {
		return
	}
	if s.spacing && s.outputSeen {
		s.mu.Lock()
		endedWithNewline := s.lastOutputEndedWithNewline
		s.mu.Unlock()
		if endedWithNewline {
			_, _ = fmt.Fprint(os.Stderr, "\n")
		} else {
			_, _ = fmt.Fprint(os.Stderr, "\n\n")
		}
	}
	duration := time.Since(s.start).Round(time.Millisecond)
	shadowPrintLine(s.cmd, ShadowAfter, duration, s.async)
}

type shadowOutputWriter struct {
	ctx *shadowContext
	w   io.Writer
}

// wrapShadowWriter tracks output only when the default formatter owns spacing.
func wrapShadowWriter(out io.Writer, shadow *shadowContext) io.Writer {
	if shadow != nil && shadow.spacing {
		return &shadowOutputWriter{ctx: shadow, w: out}
	}
	return out
}

// Write forwards output while tracking spacing for shadow output.
func (s *shadowOutputWriter) Write(p []byte) (int, error) {
	if s.ctx != nil && s.ctx.spacing && len(p) > 0 {
		s.ctx.mu.Lock()
		if !s.ctx.outputSeen {
			s.ctx.outputSeen = true
			first := p[0]
			if first != '\n' && first != '\r' {
				_, _ = fmt.Fprint(os.Stderr, "\n")
			}
		}
		s.ctx.lastOutputEndedWithNewline = p[len(p)-1] == '\n'
		s.ctx.mu.Unlock()
	}
	return s.w.Write(p)
}

// shadowPrintLine routes an event through custom formatting or the default terminal presentation.
func shadowPrintLine(cmd *Cmd, phase ShadowPhase, duration time.Duration, async bool) {
	if cmd == nil {
		return
	}
	rawCommand := cmd.shadowCommand()
	commandLine := rawCommand
	if cmd.shadowConfig.mask != nil {
		commandLine = cmd.shadowConfig.mask(commandLine)
	}
	event := ShadowEvent{
		Command:    commandLine,
		RawCommand: rawCommand,
		Phase:      phase,
		Duration:   duration,
		Async:      async,
	}
	if cmd.shadowConfig.formatter != nil {
		line := cmd.shadowConfig.formatter(event)
		if line != "" {
			fmt.Fprintln(os.Stderr, line)
		}
		return
	}
	prefix := cmd.shadowConfig.prefix
	if prefix == "" {
		prefix = "execx"
	}
	timing := ""
	if phase == ShadowAfter {
		timing = " (" + duration.String()
		if async {
			timing += ", async"
		}
		timing += ")"
	} else if async {
		timing = " (async)"
	}
	fmt.Fprintf(
		os.Stderr,
		"%s%s > %s%s%s%s%s\n",
		shadowBoldHighIntensityBlack,
		prefix,
		shadowReset,
		shadowHighIntensityBlack,
		commandLine,
		shadowFadedGray,
		timing+shadowReset,
	)
}

// Process represents an asynchronously running command. Its process-control and
// Wait methods may be called from separate goroutines.
type Process struct {
	pipeline *pipeline
	mode     pipeMode
	done     chan struct{}
	result   Result

	shadow *shadowContext

	resultOnce sync.Once
	mu         sync.Mutex
	killTimer  *time.Timer
}

// Wait waits for the command to complete and returns the result and any error.
// @group Process
//
// Example: wait
//
//	proc := execx.Command("go", "env", "GOOS").Start()
//	res, _ := proc.Wait()
//	fmt.Printf("%+v", res)
//	// {Stdout:darwin
//	// Stderr: ExitCode:0 Err:<nil> Duration:1.234ms signal:<nil>}
func (p *Process) Wait() (Result, error) {
	<-p.done
	return p.result, p.result.Err
}

// KillAfter terminates the process after the given duration.
// @group Process
//
// Example: kill after
//
//	proc := execx.Command("sleep", "2").Start()
//	proc.KillAfter(100 * time.Millisecond)
//	res, _ := proc.Wait()
//	fmt.Printf("%+v", res)
//	// {Stdout: Stderr: ExitCode:-1 Err:<nil> Duration:100.456ms signal:killed}
func (p *Process) KillAfter(d time.Duration) {
	p.mu.Lock()
	if p.killTimer != nil {
		p.killTimer.Stop()
	}
	p.killTimer = time.AfterFunc(d, func() {
		_ = p.Terminate()
	})
	p.mu.Unlock()
}

// Send sends a signal to the process.
// @group Process
//
// Example: send signal
//
//	proc := execx.Command("sleep", "2").Start()
//	_ = proc.Send(os.Interrupt)
//	res, _ := proc.Wait()
//	fmt.Printf("%+v", res)
//	// {Stdout: Stderr: ExitCode:-1 Err:<nil> Duration:80.123ms signal:interrupt}
func (p *Process) Send(sig os.Signal) error {
	return p.signalAll(func(proc *os.Process) error {
		return proc.Signal(sig)
	})
}

// Interrupt sends an interrupt signal to the process.
// @group Process
//
// Example: interrupt
//
//	proc := execx.Command("sleep", "2").Start()
//	_ = proc.Interrupt()
//	res, _ := proc.Wait()
//	fmt.Printf("%+v", res)
//	// {Stdout: Stderr: ExitCode:-1 Err:<nil> Duration:75.987ms signal:interrupt}
func (p *Process) Interrupt() error {
	return p.Send(os.Interrupt)
}

// Terminate kills the process immediately.
// @group Process
//
// Example: terminate
//
//	proc := execx.Command("sleep", "2").Start()
//	_ = proc.Terminate()
//	res, _ := proc.Wait()
//	fmt.Printf("%+v", res)
//	// {Stdout: Stderr: ExitCode:-1 Err:<nil> Duration:70.654ms signal:killed}
func (p *Process) Terminate() error {
	return p.signalAll(func(proc *os.Process) error {
		return proc.Kill()
	})
}

// GracefulShutdown sends a signal and escalates to kill after the timeout.
// @group Process
//
// Example: graceful shutdown
//
//	proc := execx.Command("sleep", "2").Start()
//	_ = proc.GracefulShutdown(os.Interrupt, 100*time.Millisecond)
//	res, _ := proc.Wait()
//	fmt.Println(res.IsSignal(os.Interrupt))
//	// #bool true
func (p *Process) GracefulShutdown(sig os.Signal, timeout time.Duration) error {
	if timeout <= 0 {
		return p.Terminate()
	}
	if err := p.Send(sig); err != nil {
		return err
	}
	select {
	case <-p.done:
		return nil
	case <-time.After(timeout):
	}
	_ = p.Terminate()
	<-p.done
	return nil
}

// finish publishes one immutable result and closes the synchronization channel exactly once.
func (p *Process) finish(result Result) {
	p.resultOnce.Do(func() {
		p.result = result
		p.shadow.finish()
		close(p.done)
	})
}

// signalAll applies process control to each started pipeline stage while retaining the first failure.
func (p *Process) signalAll(send func(*os.Process) error) error {
	if p == nil || p.pipeline == nil {
		return errors.New("process not started")
	}
	var firstErr error
	count := 0
	for _, stage := range p.pipeline.stages {
		if stage == nil || stage.cmd == nil || stage.cmd.Process == nil {
			continue
		}
		count++
		if err := send(stage.cmd.Process); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	if count == 0 && firstErr == nil {
		return errors.New("process not started")
	}
	return firstErr
}
