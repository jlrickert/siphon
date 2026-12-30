package fakeengine

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
)

// toolVersionText is what the tools print for --version.
const toolVersionText = "fake tool 1.0"

// RunToolIfAsked runs the fake dump or load program and exits, when the
// process was started as one (ToolEnv names it). Call it first in TestMain.
func RunToolIfAsked() {
	which := os.Getenv(ToolEnv)
	if which == "" {
		return
	}
	os.Exit(runTool(which, os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

// LookPath finds the fake tools: both are the running test binary.
func LookPath(name string) (string, error) {
	switch name {
	case DumpTool, LoadTool:
		return os.Executable()
	}
	return "", fmt.Errorf("%s: no such fake tool", name)
}

func runTool(which string, args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fail := func(code int, err error) int {
		_, _ = fmt.Fprintf(stderr, "%s: %v\n", which, err)
		return code
	}
	if len(args) == 1 && args[0] == "--version" {
		_, _ = fmt.Fprintln(stdout, toolVersionText)
		return 0
	}
	flags := flag.NewFlagSet(which, flag.ContinueOnError)
	flags.SetOutput(stderr)
	host := flags.String("host", "", "")
	port := flags.Int("port", 0, "")
	socket := flags.String("socket", "", "")
	file := flags.String("file", "", "")
	database := flags.String("database", "", "")
	user := flags.String("user", "", "")
	passwordFile := flags.String("password-file", "", "")
	preauthenticated := flags.Bool("preauthenticated", false, "")
	_ = flags.Bool("lock", false, "")
	dump := flags.String("request", "", "")
	if err := flags.Parse(args); err != nil {
		return 2
	}

	ctx := context.Background()
	var b backend
	switch {
	case *file != "":
		fb, err := openFile(*file)
		if err != nil {
			return fail(2, err)
		}
		b = fb
	default:
		var conn net.Conn
		var err error
		if *socket != "" {
			conn, err = net.Dial("unix", *socket)
		} else {
			conn, err = net.Dial("tcp", net.JoinHostPort(*host, strconv.Itoa(*port)))
		}
		if err != nil {
			return fail(2, err)
		}
		hello := request{User: *user, Database: *database, Preauthenticated: *preauthenticated}
		if *passwordFile != "" {
			data, err := os.ReadFile(*passwordFile)
			if err != nil {
				return fail(2, err)
			}
			hello.Password = string(data)
		}
		sb, err := dialServer(ctx, conn, hello)
		if err != nil {
			return fail(2, err)
		}
		b = sb
	}
	defer func() { _ = b.close() }()

	switch which {
	case DumpTool:
		var req DumpRequest
		if err := json.Unmarshal([]byte(*dump), &req); err != nil {
			return fail(2, fmt.Errorf("--request: %w", err))
		}
		resp, err := b.do(ctx, request{Op: "dump", Dump: &req})
		if err != nil {
			return fail(2, err)
		}
		w := bufio.NewWriter(stdout)
		for _, s := range resp.Statements {
			if _, err := w.WriteString(s.Line()); err != nil {
				return fail(2, err)
			}
		}
		if err := w.Flush(); err != nil {
			return fail(2, err)
		}
		return 0
	case LoadTool:
		statements, err := readStatements(stdin)
		if err != nil {
			return fail(1, err)
		}
		if _, err := b.do(ctx, request{Op: "apply", Statements: statements}); err != nil {
			return fail(1, err)
		}
		return 0
	}
	return fail(2, errors.New("unknown tool"))
}

// readStatements reads a dump: one statement per line, blank lines aside.
func readStatements(r io.Reader) ([]Statement, error) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64<<10), 64<<20)
	var statements []Statement
	for n := 1; scanner.Scan(); n++ {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var s Statement
		if err := json.Unmarshal([]byte(line), &s); err != nil {
			return nil, fmt.Errorf("line %d: not a statement: %w", n, err)
		}
		statements = append(statements, s)
	}
	return statements, scanner.Err()
}
