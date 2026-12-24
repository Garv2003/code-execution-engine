package sandbox_test

// These tests run real containers. They need Docker and are skipped unless
// CEE_LIVE=1. CEE_LANGS limits the languages; WARM_POOL_ENABLED and
// WARM_POOL_SIZE select the pooled path.

import (
	"context"
	"crypto/rand"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/garv2003/code-execution-engine/internal/config"
	"github.com/garv2003/code-execution-engine/internal/models"
	"github.com/garv2003/code-execution-engine/internal/sandbox"
)

func liveSandbox(t *testing.T) (*sandbox.DockerSandbox, sandbox.LanguageConfig) {
	t.Helper()
	if os.Getenv("CEE_LIVE") != "1" {
		t.Skip("set CEE_LIVE=1 to run against Docker")
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	langs, err := sandbox.LoadLanguageConfig("../../languages.json")
	if err != nil {
		t.Fatal(err)
	}
	s, err := sandbox.NewDockerSandbox(cfg, langs)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s, langs
}

// run executes one job the way the worker does.
func run(t *testing.T, s *sandbox.DockerSandbox, job *models.Job) *models.ExecutionResult {
	t.Helper()
	job.ID = "test-" + rand.Text()
	ctx, cancel := context.WithTimeout(context.Background(), job.Timeout+2*time.Minute)
	defer cancel()
	res, err := s.Run(ctx, job)
	if err != nil {
		t.Fatalf("sandbox error: %v", err)
	}
	return res
}

func python(code string) *models.Job {
	return &models.Job{Language: "python", Code: code, Timeout: 5 * time.Second}
}

// echoPrograms read a line from stdin and print "got <line>".
var echoPrograms = map[string]string{
	"python":     `print("got " + input())`,
	"golang":     "package main\nimport \"fmt\"\nfunc main() { var s string; fmt.Scan(&s); fmt.Println(\"got\", s) }",
	"cpp":        "#include <iostream>\nint main() { std::string s; std::cin >> s; std::cout << \"got \" << s << std::endl; }",
	"c":          "#include <stdio.h>\nint main(void) { char s[99]; scanf(\"%98s\", s); printf(\"got %s\\n\", s); return 0; }",
	"javascript": `console.log("got " + require("fs").readFileSync(0, "utf8").trim())`,
	"typescript": `const s: string = await new Response(Deno.stdin.readable).text(); console.log("got " + s.trim());`,
	"java":       "public class Solution { public static void main(String[] a) { System.out.println(\"got \" + new java.util.Scanner(System.in).next()); } }",
	"rust":       "fn main() { let mut s = String::new(); std::io::stdin().read_line(&mut s).unwrap(); println!(\"got {}\", s.trim()); }",
	"ruby":       `puts "got " + gets.strip`,
	"php":        `<?php echo "got " . trim(fgets(STDIN)) . "\n";`,
	"bash":       `read -r s; echo "got $s"`,
	"perl":       `my $s = <STDIN>; chomp $s; print "got $s\n";`,
	"lua":        `print("got " .. io.read())`,
	"dart":       "import 'dart:io';\nvoid main() { print('got ${stdin.readLineSync()}'); }",
	"julia":      `println("got ", readline())`,
	"r":          `cat("got", readLines(file("stdin"), n = 1), "\n")`,
	"elixir":     `IO.puts("got " <> String.trim(IO.gets("")))`,
	"erlang":     "-module(solution).\n-export([main/0]).\nmain() -> {ok, [S]} = io:fread(\"\", \"~s\"), io:format(\"got ~s~n\", [S]).",
	"clojure":    `(println "got" (read-line))`,
	"haskell":    `main = getLine >>= putStrLn . ("got " ++)`,
}

func TestLiveEveryLanguage(t *testing.T) {
	s, langs := liveSandbox(t)
	only := os.Getenv("CEE_LANGS")
	for lang, spec := range langs {
		if only != "" && !strings.Contains(","+only+",", ","+lang+",") {
			continue
		}
		t.Run(lang, func(t *testing.T) {
			code, ok := echoPrograms[lang]
			if !ok {
				t.Fatal("no test program for this language")
			}
			res := run(t, s, &models.Job{
				Language: lang, Code: code, Stdin: "hello\n",
				Timeout: time.Duration(spec.TimeoutMS) * time.Millisecond,
			})
			if !strings.Contains(res.Stdout, "got hello") || res.ExitCode != 0 {
				t.Fatalf("timeout=%v oom=%v exit=%d stdout=%q stderr=%.300q", res.Timeout, res.OOM, res.ExitCode, res.Stdout, res.Stderr)
			}
			t.Logf("%.1fs, limit %.0fs", res.TimeUsed.Seconds(), float64(spec.TimeoutMS)/1000)
		})
	}
}

func TestLiveMissingStdinIsEndOfFile(t *testing.T) {
	s, _ := liveSandbox(t)
	res := run(t, s, python("import sys\nprint(repr(sys.stdin.read()))"))
	if res.Timeout || res.Stdout != "''\n" {
		t.Fatalf("timeout=%v stdout=%q", res.Timeout, res.Stdout)
	}
}

func TestLiveTimeoutIsReportedWithItsOutput(t *testing.T) {
	s, _ := liveSandbox(t)
	job := python("print('started', flush=True)\nwhile True: pass")
	job.Timeout = 3 * time.Second
	for i := 0; i < 3; i++ {
		res := run(t, s, job)
		if !res.Timeout || res.Stdout != "started\n" {
			t.Fatalf("run %d: timeout=%v stdout=%q", i, res.Timeout, res.Stdout)
		}
	}
}

func TestLiveMemoryLimit(t *testing.T) {
	s, _ := liveSandbox(t)
	res := run(t, s, python("x = bytearray(200 * 1024 * 1024)\nfor i in range(0, len(x), 4096): x[i] = 1\nprint('escaped')"))
	if !res.OOM || strings.Contains(res.Stdout, "escaped") {
		t.Fatalf("a program used more than its limit: oom=%v exit=%d stdout=%q", res.OOM, res.ExitCode, res.Stdout)
	}
}

func TestLiveNoNetwork(t *testing.T) {
	s, _ := liveSandbox(t)
	res := run(t, s, python("import socket\ntry:\n  socket.create_connection(('1.1.1.1', 53), 2); print('online')\nexcept OSError: print('offline')"))
	if res.Stdout != "offline\n" {
		t.Fatalf("stdout=%q stderr=%q", res.Stdout, res.Stderr)
	}
}

func TestLiveForkBombIsContained(t *testing.T) {
	s, _ := liveSandbox(t)
	res := run(t, s, python("import os,time\nn = 0\ntry:\n  while n < 5000:\n    if os.fork() == 0: time.sleep(60)\n    n += 1\nexcept OSError: print('stopped', n < 300, flush=True)\nos._exit(0)"))
	if !strings.Contains(res.Stdout, "stopped True") {
		t.Fatalf("timeout=%v oom=%v stdout=%q", res.Timeout, res.OOM, res.Stdout)
	}
}

func TestLiveOutputIsCapped(t *testing.T) {
	s, _ := liveSandbox(t)
	res := run(t, s, python("print('x' * 5_000_000)"))
	if !res.OutputTruncated || len(res.Stdout) != 1<<20 {
		t.Fatalf("truncated=%v length=%d", res.OutputTruncated, len(res.Stdout))
	}
}

func TestLiveExitCodeAndExtraFiles(t *testing.T) {
	s, _ := liveSandbox(t)
	job := python("import sys\nprint(open('data.txt').read())\nsys.exit(3)")
	job.Files = map[string]string{"data.txt": "from file"}
	res := run(t, s, job)
	if res.ExitCode != 3 || res.Stdout != "from file\n" {
		t.Fatalf("exit=%d stdout=%q stderr=%q", res.ExitCode, res.Stdout, res.Stderr)
	}
}
