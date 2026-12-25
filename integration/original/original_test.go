// Package original_test runs the same transfer through the original rsync and
// through this one, and compares the destinations.
package original_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/0magnet/rsync/rsynccmd"
)

const serverEnv = "RSYNC_ORIGINAL_TEST_SERVER"

type discard struct{ io.Writer }

func (discard) Close() error { return nil }

// TestMain lets the test binary be the remote shell: "BINARY host rsync --server ...".
func TestMain(m *testing.M) {
	switch server := os.Getenv(serverEnv); server {
	case "":
		os.Exit(m.Run())
	case "this":
		cmd := rsynccmd.Command("rsync", os.Args[3:]...)
		cmd.Stdin, cmd.Stdout, cmd.Stderr, cmd.DontRestrict = os.Stdin, os.Stdout, os.Stderr, true
		if _, err := cmd.Run(context.Background()); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	default:
		// The original escapes the arguments for a shell.
		cmd := exec.Command("/bin/sh", "-c", server+" "+strings.Join(os.Args[3:], " "))
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		if cmd.Run() != nil {
			os.Exit(1)
		}
	}
}

var old = time.Unix(1_600_000_000, 0)

func trees(t *testing.T) (src, dst string) {
	t.Helper()
	dir := t.TempDir()
	src, dst = filepath.Join(dir, "s"), filepath.Join(dir, "d")
	for name, content := range map[string]string{
		"s/a": "a", "s/sub/b.txt": "x*y", "s/x.log": "l", "s/sub/deep/y.log": "dl",
		"s/logs/one": "1", "s/sp ace/f": "sp", "s/new.txt": "n", "s/é.txt": "é", "s/t1/f": "f", "s/t2": "F",
		"d/s/old/q": "q", "d/old.txt": "old", "d/keep.log": "k", "d/gone/in/g.log": "g",
		"d/gone/g.txt": "g", "d/logs/zzz": "z", "d/new.txt": "NEWER", "d/sub/r.log": "r",
		"d/t1": "F", "d/t2/x/y": "deep", "outside/kept": "kept",
	} {
		name = filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for name, target := range map[string]string{"s/link": "a", "s/t3": "b", "d/t3": "a", "d/sub/deep": "../../outside"} {
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(src, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, mode := range map[string]fs.FileMode{
		"s/logs": 0o775 | fs.ModeSetgid, "s/empty": 0o777 | fs.ModeSticky, "s/a": 0o751 | fs.ModeSetuid,
		"d/sub": 0o755 | fs.ModeSetgid, "d/gone": 0o755 | fs.ModeSetgid,
	} {
		if err := os.Chmod(filepath.Join(dir, name), mode); err != nil {
			t.Fatal(err)
		}
	}
	var names []string
	filepath.WalkDir(dir, func(name string, d fs.DirEntry, _ error) error {
		if d.Type()&fs.ModeSymlink == 0 {
			names = append(names, name)
		}
		return nil
	})
	for _, name := range slices.Backward(names) {
		if err := os.Chtimes(name, old, old); err != nil {
			t.Fatal(err)
		}
	}
	later := old.Add(time.Hour)
	if err := os.Chtimes(filepath.Join(dst, "new.txt"), later, later); err != nil {
		t.Fatal(err)
	}
	return src, dst
}

func content(t *testing.T, dst string) string {
	t.Helper()
	var b strings.Builder
	filepath.WalkDir(filepath.Dir(dst), func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			t.Fatal(err)
		}
		st, err := d.Info()
		if err != nil {
			t.Fatal(err)
		}
		rel, _ := filepath.Rel(filepath.Dir(dst), name)
		fmt.Fprintf(&b, "%s %v", rel, st.Mode())
		switch {
		case st.Mode()&fs.ModeSymlink != 0:
			target, _ := os.Readlink(name)
			fmt.Fprintf(&b, " -> %s", target)
		case st.Mode().IsRegular():
			data, _ := os.ReadFile(name)
			fmt.Fprintf(&b, " %x", sha256.Sum256(data))
			fallthrough
		case strings.Count(rel, "/") > 0: // not d itself, which is not in the transfer
			if st.ModTime().Before(time.Now().Add(-time.Hour)) {
				fmt.Fprintf(&b, " %d", st.ModTime().Unix())
			}
		}
		b.WriteString("\n")
		return nil
	})
	return b.String()
}

func TestAsOriginal(t *testing.T) {
	original, err := exec.LookPath("rsync")
	if err != nil || runtime.GOOS != "linux" {
		t.Skip("needs the original rsync")
	}
	if out, _ := exec.Command(original, "--version").Output(); !strings.Contains(string(out), "samba.org") {
		t.Skip("rsync here is not the original one")
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	// The first word is the source.
	for _, line := range []string{
		"s/ -a --delete",
		"s -a --delete",
		"s/ -a --delete -n",
		"s/ -a -u --delete",
		"s/ -a --exclude=*.log",
		"s/ -a --delete --exclude=*.log",
		"s -a --delete --exclude=*.log",
		"s/ -a --delete --exclude=/logs/ --exclude=gone",
		"s/ -a --delete --include=*.txt --include=*/ --exclude=*",
		"s/ -a --exclude=sub/** --exclude=**/f",
		"s/ -a --exclude=/sub/deep/***",
		"s/ -a --exclude=[xy].log --exclude=?.txt --exclude=[!a]*/",
		"s -a --exclude=/s/sub --exclude=/logs",
		"s/ -a --filter=-_x.log --filter=! --exclude=a",
		"s/a -a --delete",
		"s/ -r",
	} {
		words := strings.Fields(line)
		source, options := words[0], words[1:]
		run := func(client, server, direction string) string {
			src, dst := trees(t)
			from, to := filepath.Dir(src)+"/"+source, dst+"/"
			args := slices.Clone(options)
			if direction != "local" {
				args = append(args, "-e", self)
			}
			if direction == "upload" {
				to = "host:" + to
			}
			if direction == "download" {
				from = "host:" + from
			}
			args = append(args, from, to)
			t.Setenv(serverEnv, server)
			defer os.Unsetenv(serverEnv)
			var out strings.Builder
			var err error
			if client == "this" {
				cmd := rsynccmd.Command("rsync", args...)
				cmd.Stdout, cmd.Stderr, cmd.DontRestrict = discard{&out}, discard{&out}, true
				_, err = cmd.Run(context.Background())
			} else {
				cmd := exec.Command(client, args...)
				cmd.Stdout, cmd.Stderr = &out, &out
				err = cmd.Run()
			}
			t.Logf("%s, %s to %s, %s: %v\n%s", line, client, server, direction, err, out.String())
			return content(t, dst) + fmt.Sprintln("problem:", err != nil)
		}
		want := run(original, "", "local")
		for _, c := range [][3]string{
			{"this", "", "local"},
			{"this", "this", "upload"}, {"this", original, "upload"}, {original, "this", "upload"},
			{"this", "this", "download"}, {"this", original, "download"}, {original, "this", "download"},
		} {
			if got := run(c[0], c[1], c[2]); got != want {
				t.Errorf("%s, %s to %s, %s:\ngot\n%s\nwant\n%s", line, c[0], c[1], c[2], got, want)
			}
		}
	}
}

// One file that cannot be read must not keep the others from being copied.
func TestUnreadable(t *testing.T) {
	if os.Geteuid() == 0 || runtime.GOOS == "windows" {
		t.Skip("needs a file that cannot be read")
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, direction := range []string{"local", "upload", "download"} {
		src, dst := trees(t)
		if err := os.Chmod(filepath.Join(src, "a"), 0); err != nil {
			t.Fatal(err)
		}
		from, to := src+"/", dst+"/"
		if direction == "upload" {
			to = "host:" + to
		}
		if direction == "download" {
			from = "host:" + from
		}
		t.Setenv(serverEnv, "this")
		cmd := rsynccmd.Command("rsync", "-r", "-e", self, from, to)
		cmd.Stdout, cmd.Stderr, cmd.DontRestrict = discard{io.Discard}, discard{io.Discard}, true
		if _, err := cmd.Run(context.Background()); err == nil {
			t.Errorf("%s: no error although a file could not be read", direction)
		}
		if _, err := os.Stat(filepath.Join(dst, "x.log")); err != nil {
			t.Errorf("%s: %v", direction, err)
		}
		os.Unsetenv(serverEnv)
	}
}

// TestList compares what one path alone prints.
func TestList(t *testing.T) {
	original, err := exec.LookPath("rsync")
	if err != nil {
		t.Skip("there is no original rsync here")
	}
	src, _ := trees(t)
	if err := os.WriteFile(filepath.Join(src, "large"), make([]byte, 1_234_567), 0o751); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("a", filepath.Join(src, "listed")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(src, "sub"), 0o755|os.ModeSticky|os.ModeSetgid); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{src}, {src + "/"}, {"-r", src + "/"}, {"-a", src}, {src + "/large"}, {"-a", "--exclude=*.log", src + "/"}} {
		want, err := exec.Command(original, append([]string{"--protocol=27", "-8"}, args...)...).Output()
		if err != nil {
			t.Fatal(err)
		}
		var got bytes.Buffer
		cmd := rsynccmd.Command("rsync", args...)
		cmd.Stdout, cmd.Stderr, cmd.DontRestrict = discard{&got}, discard{os.Stderr}, true
		if _, err := cmd.Run(context.Background()); err != nil {
			t.Errorf("%q: %v", args, err)
		}
		if got.String() != string(want) {
			t.Errorf("%q:\n%s\nwant\n%s", args, got.String(), want)
		}
	}
}

// TestMissingSource copies the other sources, deletes nothing and fails.
func TestMissingSource(t *testing.T) {
	for _, at := range []int{0, 1} {
		src, dst := trees(t)
		sources := []string{src + "/sub/"}
		sources = slices.Insert(sources, at, src+"/missing")
		cmd := rsynccmd.Command("rsync", append(append([]string{"-a", "--delete"}, sources...), dst)...)
		cmd.Stdout, cmd.Stderr, cmd.DontRestrict = discard{io.Discard}, discard{io.Discard}, true
		if _, err := cmd.Run(context.Background()); err == nil {
			t.Error("no error for the missing source")
		}
		for _, name := range []string{"b.txt", "old.txt"} {
			if _, err := os.Stat(filepath.Join(dst, name)); err != nil {
				t.Error(err)
			}
		}
	}
}
