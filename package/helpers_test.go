package tools

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

// expectError checks the words of an error; none means there must be none.
func expectError(t *testing.T, err error, words ...string) {
	t.Helper()

	if (err != nil) != (len(words) > 0) {
		t.Errorf("got error %v, expected %q", err, words)
		return
	}

	for _, word := range words {
		if !strings.Contains(err.Error(), word) {
			t.Errorf("%q is not in: %v", word, err)
		}
	}
}

// ----------------------------------------------------------------- Folders

// tree makes a project and a second folder next to one that is not allowed.
func tree(t *testing.T) (top string, folders *Folders) {
	t.Helper()
	top, _ = filepath.EvalSymlinks(t.TempDir())

	for name, text := range map[string]string{
		"project/main.go":            "package main",
		"project/source/helper.go":   "package source",
		"project/.git/config":        "secret",
		"project/nested/.GIT/config": "secret",
		"project/config/private/key": "secret",
		"project/config/open":        "fine",
		"project/server.pem":         "secret",
		"second/notes.txt":           "notes",
		"outside/secret.txt":         "secret",
	} {
		path := filepath.Join(top, name)
		os.MkdirAll(filepath.Dir(path), 0o755)
		os.WriteFile(path, []byte(text), 0o644)
	}

	for name, target := range map[string]string{
		"project/out":         "../outside",
		"project/out_file":    top + "/outside/secret.txt",
		"project/broken":      "../outside/nothing",
		"project/to_git":      ".git",
		"project/to_main":     "source/../main.go",
		"project/chain":       "to_main",
		"project/loop":        "loop",
		"project/.git_link":   "main.go",
		"project/key.pem":     "main.go",
		"project/to_second":   "../second",
		"project/source/up":   "..",
		"outside/way_in":      "../project",
		"project/source/gone": "not_there",
	} {
		if err := os.Symlink(target, filepath.Join(top, name)); err != nil {
			t.Fatal(err)
		}
	}

	folders, err := OpenFolders([]string{top + "/project", top + "/second"}, ".git", "*.pem", "config/private/")

	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { folders.Close() })

	return top, folders
}

type placeTest struct{ given, path, problem string }

func expectPlaces(t *testing.T, find func(given string) (Place, error), tests []placeTest) {
	t.Helper()

	for _, test := range tests {
		place, err := find(test.given)

		if test.problem != "" {
			expectError(t, err, test.problem)
			continue
		}

		if err != nil || place.Path != test.path {
			t.Errorf("%s: got %q and %v, expected %q", test.given, place.Path, err, test.path)
		}
	}
}

func TestFindStaysInTheFolders(t *testing.T) {
	top, folders := tree(t)

	expectPlaces(t, folders.Find, []placeTest{
		{"main.go", "main.go", ""},
		{"./source/../main.go", "main.go", ""},
		{top + "/project/main.go", "main.go", ""},
		{".", ".", ""},
		{"new/folder/file.go", "new/folder/file.go", ""},
		{"to_main", "main.go", ""},
		{"chain", "main.go", ""},
		{"source/up/main.go", "main.go", ""},
		{"source/gone", "source/not_there", ""},
		{"config/open", "config/open", ""},
		{"private/key", "private/key", ""}, // only config/private is denied
		{"to_second/notes.txt", top + "/second/notes.txt", ""},
		{top + "/second/notes.txt", top + "/second/notes.txt", ""},
		{top + "/outside/way_in/main.go", "main.go", ""},
		{"..", "", "outside"},
		{"../outside/secret.txt", "", "outside"},
		{"../project_other", "", "outside"},
		{"/etc/passwd", "", "outside"},
		{"out/secret.txt", "", "outside"},
		{"out/not_there", "", "outside"},
		{"out_file", "", "outside"},
		{"broken", "", "outside"},
		{"/proc/self/root/etc/passwd", "", "outside"},
		{"loop", "", "too many links"},
		{"a\x00b", "", "zero byte"},
		{".git/config", "", "closed"},
		{".git", "", "closed"},
		{".Git/config", "", "closed"},
		{"nested/.GIT/config", "", "closed"},
		{"to_git/config", "", "closed"},
		{"server.pem", "", "closed"},
		{"key.pem", "", "closed"}, // the link's own name
		{"config/private", "", "closed"},
		{"config/PRIVATE/key", "", "closed"},
	})

	place, err := folders.Find("new.txt")
	expectError(t, err)

	if err := place.Root.WriteFile(place.Name, []byte("new"), 0o644); err != nil || place.Full != top+"/project/new.txt" {
		t.Error(err, place.Full)
	}
}

// The innermost folder counts, whose own name may be denied in the other.
func TestFoldersInFolders(t *testing.T) {
	top, _ := tree(t)

	for _, paths := range [][]string{{"/project", "/project/config/private"}, {"/project/config/private", "/project"}} {
		folders, err := OpenFolders([]string{top + paths[0], top + paths[1]}, "config/private")
		expectError(t, err)

		place, err := folders.Find(top + "/project/config/private/key")

		if err != nil || place.Name != "key" {
			t.Errorf("%q: %+v, %v", paths, place.Name, err)
		}

		folders.Close()
	}
}

// A folder that was opened by name is open, whatever it is in.
func TestOpenFolderInADeniedOne(t *testing.T) {
	top, _ := tree(t)
	folders, err := OpenFolders([]string{top + "/project", top + "/project/config/private"}, "config")
	expectError(t, err)

	defer folders.Close()

	_, err = folders.Find("config/private/key")
	expectError(t, err)
	_, err = folders.Find("config/open")
	expectError(t, err, "closed")
}

// A denied path counts in every folder that holds it, not only the innermost.
func TestDeniedPathInFoldersInFolders(t *testing.T) {
	top, _ := tree(t)
	folders, err := OpenFolders([]string{top + "/project", top + "/project/config", top + "/project/nested"}, "config/private", "nested/.git/config")
	expectError(t, err)

	defer folders.Close()

	_, _, err = folders.Read("config/private/key", 100)
	expectError(t, err, "closed")
	_, _, err = folders.Read("config/open", 100)
	expectError(t, err)
	_, err = folders.FindEntry("nested/.GIT")
	expectError(t, err, "holds .GIT/config")
}

// Root goes one step at a time, and so follows links that are too deep for
// the system to tell that they are links.
func TestFindRefusesLongPaths(t *testing.T) {
	top, folders := tree(t)
	root, err := os.OpenRoot(top + "/project")
	expectError(t, err)

	defer root.Close()

	folder := strings.Repeat("d", 200)
	deep := strings.Repeat(folder+"/", 21)
	expectError(t, root.MkdirAll(deep, 0o755))
	expectError(t, root.Symlink(strings.Repeat("../", 21)+"server.pem", deep+"link"))

	defer root.RemoveAll(folder)

	_, _, err = folders.Read(deep+"link", 100)
	expectError(t, err, "too long")

	visited, err := follow("/" + strings.Repeat("a/", 3000))

	if err == nil || len(visited) > 0 {
		t.Errorf("%d steps were kept, %v", len(visited), err)
	}
}

func TestFindEntry(t *testing.T) {
	top, folders := tree(t)

	expectPlaces(t, folders.FindEntry, []placeTest{
		{"main.go", "main.go", ""},
		{"out", "out", ""}, // the link, not where it leads
		{"source", "source", ""},
		{"not_there", "not_there", ""},
		{"source/up/chain", "chain", ""},
		{"out/secret.txt", "", "outside"},
		{".", "", "must stay"},
		{"../second", "", "must stay"},
		{"nested", "", "holds nested/.GIT"},
		{"config", "", "holds config/private"},
		{"key.pem", "", "closed"},
		{".git", "", "closed"},
	})

	place, _ := folders.FindEntry("out")

	if err := place.Root.Remove(place.Name); err != nil {
		t.Error(err)
	}

	if _, err := os.Stat(top + "/outside/secret.txt"); err != nil {
		t.Error("deleting the link deleted what it leads to")
	}
}

func TestDeniedPatterns(t *testing.T) {
	for _, pattern := range []string{"", ".", "/etc", "../x", "a/**/b", "[", "**"} {
		if _, err := OpenFolders([]string{t.TempDir()}, pattern); err == nil {
			t.Errorf("%q was accepted", pattern)
		}
	}

	folders, err := OpenFolders([]string{t.TempDir()}, "**/.env")
	expectError(t, err)

	_, err = folders.Find("deep/down/.env")
	expectError(t, err, "closed")

	_, err = OpenFolders(nil)
	expectError(t, err, "no folders")

	_, err = OpenFolders([]string{"/not/there"})
	expectError(t, err, "no such file")
}

func TestRead(t *testing.T) {
	top, folders := tree(t)
	syscall.Mkfifo(top+"/project/pipe", 0o644)

	data, place, err := folders.Read("chain", 12)

	if err != nil || string(data) != "package main" || place.Path != "main.go" {
		t.Errorf("%q %+v %v", data, place, err)
	}

	for given, words := range map[string][]string{
		"main.go ":        {"does not exist", "Did you mean main.go?"},
		"mian.go":         {"does not exist", "Did you mean main.go?"},
		"HELPER.go":       {"does not exist", "Did you mean source/helper.go?"},
		"lib/helper.go":   {"Did you mean source/helper.go?"},
		"note.txt":        {"does not exist", "Check the name"},
		"key":             {"does not exist", "Check the name"}, // a denied one is not named
		"source":          {"is a folder"},
		"pipe":            {"a pipe or a device"},
		"/etc/passwd":     {"outside", top + "/project or " + top + "/second"},
		"source/up/.git":  {"closed"},
		"main.go/file.go": {"main.go/file.go"},
	} {
		_, _, err := folders.Read(given, 1000)
		expectError(t, err, words...)
	}

	if data, _, err := folders.Read("main.go", math.MaxInt64); err != nil || string(data) != "package main" {
		t.Errorf("%q, %v", data, err)
	}

	_, _, err = folders.Read("main.go", 11)
	expectError(t, err, "has 12 bytes", "is 11")
	_, _, err = folders.Read(top+"/second/note.txt", 100)
	expectError(t, err, "Did you mean "+top+"/second/notes.txt?")
}

// What is read or written may be replaced after it was checked, by a pipe or
// by a link to what is denied.
func TestFileReplacedWhileItIsUsed(t *testing.T) {
	top, folders := tree(t)
	project := top + "/project/"
	syscall.Mkfifo(project+"pipe", 0o644)

	ctx, stop := context.WithCancel(context.Background())
	swapping, used := make(chan struct{}), make(chan struct{})

	go func() {
		defer close(swapping)

		for ctx.Err() == nil {
			os.WriteFile(project+"new_file", []byte("text"), 0o644)
			os.Rename(project+"new_file", project+"swapped")
			os.Link(project+"pipe", project+"new_pipe")
			os.Rename(project+"new_pipe", project+"swapped")
			os.Symlink("server.pem", project+"new_link")
			os.Rename(project+"new_link", project+"swapped")
		}
	}()

	go func() {
		defer close(used)

		for range 2000 {
			if data, _, err := folders.Read("swapped", 100); err == nil && string(data) != "text" {
				t.Errorf("read %q", data)
			}
		}

		for range 100 {
			folders.Write("swapped", []byte("text"))
		}
	}()

	select {
	case <-used:
	case <-time.After(20 * time.Second):
		t.Error("it waits for the pipe")
	}

	stop()
	<-swapping
}

// Others must not read a private file while its new content is written.
func TestWriteKeepsPrivateFilesPrivate(t *testing.T) {
	top, folders := tree(t)
	os.WriteFile(top+"/project/private.txt", []byte("old"), 0o600)
	written := make(chan error, 1)

	go func() {
		_, err := folders.Write("private.txt", make([]byte, 8<<20))
		written <- err
	}()

	for {
		select {
		case err := <-written:
			expectError(t, err)
			return
		default:
		}

		found, _ := filepath.Glob(top + "/project/.writing-*")

		for _, path := range found {
			if info, err := os.Stat(path); err == nil && info.Mode().Perm() != 0o600 {
				t.Fatalf("it can be read by others: %v", info.Mode())
			}
		}
	}
}

func TestWrite(t *testing.T) {
	top, folders := tree(t)
	os.WriteFile(top+"/project/run.sh", []byte("old and longer"), 0o750)
	os.WriteFile(top+"/project/fixed", []byte("old"), 0o444)
	syscall.Mkfifo(top+"/project/pipe", 0o644)

	for _, test := range []struct {
		given, file string
		permissions fs.FileMode
	}{
		{"run.sh", "project/run.sh", 0o750},
		{"new/folder/file.go", "project/new/folder/file.go", 0o644},
		{"chain", "project/main.go", 0o644}, // where the link leads
		{"source/gone", "project/source/not_there", 0o644},
		{top + "/second/notes.txt", "second/notes.txt", 0o644},
	} {
		_, err := folders.Write(test.given, []byte("new"))
		expectError(t, err)
		data, _ := os.ReadFile(filepath.Join(top, test.file))
		info, err := os.Lstat(filepath.Join(top, test.file))

		if err != nil || string(data) != "new" || info.Mode() != test.permissions {
			t.Errorf("%s: %q, %v, %v", test.given, data, info, err)
		}
	}

	if target, _ := os.Readlink(top + "/project/chain"); target != "to_main" {
		t.Error("the link was replaced")
	}

	for given, word := range map[string]string{
		"source":          "is a folder",
		"pipe":            "a pipe or a device",
		"broken":          "outside",
		".git/config":     "closed",
		"new/key.pem":     "closed",
		"main.go/file.go": "not a directory",
	} {
		_, err := folders.Write(given, []byte("new"))
		expectError(t, err, word)
	}

	if os.Getuid() != 0 {
		_, err := folders.Write("fixed", []byte("new"))
		expectError(t, err, "may not")

		// The old file stays whole when the new one cannot be written.
		os.Chmod(top+"/project/source", 0o555)
		_, err = folders.Write("source/helper.go", []byte("new"))
		os.Chmod(top+"/project/source", 0o755)
		expectError(t, err, "may not")
	}

	if data, _ := os.ReadFile(top + "/project/source/helper.go"); string(data) != "package source" {
		t.Errorf("%q", data)
	}

	filepath.WalkDir(top, func(path string, _ fs.DirEntry, _ error) error {
		if strings.Contains(path, ".writing-") {
			t.Error("left behind:", path)
		}

		return nil
	})
}

func TestWalk(t *testing.T) {
	top, folders := tree(t)
	os.Symlink("server.pem", top+"/project/readme.txt")

	var visited []string

	omissions, err := folders.Walk(context.Background(), "", func(place Place, _ fs.DirEntry) error {
		visited = append(visited, place.Path)

		// A command may open what it is given, also when it is a link.
		if data, err := place.Root.ReadFile(place.Name); err == nil && string(data) == "secret" {
			t.Errorf("%s leads to what is denied", place.Path)
		}

		return nil
	})

	expectError(t, err)

	for _, expected := range []string{".", "main.go", "source/helper.go", "config/open", "out"} {
		if !slices.Contains(visited, expected) {
			t.Errorf("%s was not visited: %q", expected, visited)
		}
	}

	for _, path := range visited {
		if strings.Contains(strings.ToLower(path), ".git/") || strings.HasSuffix(path, ".pem") || strings.Contains(path, "private") || strings.HasPrefix(path, "out/") {
			t.Errorf("%s was visited", path)
		}
	}

	if len(omissions) != 2 || !strings.HasPrefix(omissions[0].What, "7 closed to these tools, such as .git") || !strings.Contains(omissions[1].What, "behind a link") {
		t.Errorf("%+v", omissions)
	}

	ctx, stop := context.WithCancel(context.Background())
	stop()

	_, err = folders.Walk(ctx, "", func(Place, fs.DirEntry) error { return nil })
	expectError(t, err, "canceled")
	_, err = folders.Walk(context.Background(), "sorce", func(Place, fs.DirEntry) error { return nil })
	expectError(t, err, "Did you mean source?")
}

func TestNoLinks(t *testing.T) {
	top, folders := tree(t)
	folders.NoLinks = true

	expectPlaces(t, folders.Find, []placeTest{
		{"main.go", "main.go", ""},
		{"source/new.go", "source/new.go", ""},
		{top + "/second/notes.txt", top + "/second/notes.txt", ""},
		{"to_main", "", "goes through a link, which these tools do not follow. Use main.go."},
		{"source/up/main.go", "", "Use main.go."},
		{"source/gone", "", "goes through a link"},
		{"to_second/notes.txt", "", "Use " + top + "/second/notes.txt."},
		{top + "/outside/way_in/main.go", "", "goes through a link"},
		{"out_file", "", "is outside"},
		{"to_git/config", "", "is closed"},
	})

	// The link itself can still be moved or deleted.
	expectPlaces(t, folders.FindEntry, []placeTest{{"to_main", "to_main", ""}, {"source/up/main.go", "", "goes through a link"}})

	_, err := folders.Write("to_main", []byte("x"))
	expectError(t, err, "goes through a link")

	omissions, err := folders.Walk(context.Background(), "", func(place Place, entry fs.DirEntry) error {
		if entry.Type()&fs.ModeSymlink != 0 {
			t.Errorf("%s was visited", place.Path)
		}

		return nil
	})
	expectError(t, err)

	if last := omissions[len(omissions)-1].What; !strings.Contains(last, "behind a link") {
		t.Errorf("the links are not named: %+v", omissions)
	}
}

// ----------------------------------------------------------------- Replace

func TestReplace(t *testing.T) {
	const file = "func one() {\n\treturn 1\n}\n\nfunc two() {\n\tif x {\n\t\treturn 2\n\t}\n}\n"

	for _, test := range []struct{ name, text, old, new, expected, note string }{
		{"exact", file, "return 1", "return 7", strings.Replace(file, "return 1", "return 7", 1), ""},
		{"removed", "a\nb\nc\n", "b\n", "", "a\nc\n", ""},
		{"line numbers", file, "1\tfunc one() {\n2\t\treturn 1", "1\tfunc one() {\nextra()\n2\t\treturn 7", strings.Replace(file, "\treturn 1", "extra()\n\treturn 7", 1), "line numbers"},
		{"numbers that belong", "1\ta\n2\tb\n", "2\tb", "2\tc", "1\ta\n2\tc\n", ""},
		{"spaces for tabs", file, "if x {\n    return 2\n}", "if y {\n    return 3\n}", strings.NewReplacer("if x", "if y", "return 2", "return 3").Replace(file), "without regard to spaces"},
		{"spaces at the end", "one  \ntwo\n", "one\ntwo", "three", "three\n", "without regard"},
		{"numbers and spaces", file, "6\t  if x {\n7\t    return 2", "6\t  if x {\n7\t    return 9", strings.Replace(file, "return 2", "return 9", 1), "line numbers"},
		{"blank lines around", "\tone\n\ttwo\n", "\n one\n\n", "\n six\n\n", "\tsix\n\ttwo\n", "without regard"},
		{"a blank line more", "\tone\n\ttwo\n", "  one\n", "  six\n\n", "\tsix\n\n\ttwo\n", "without regard"},
		{"line endings of a part", "one\r\ntwo\r\n", "one", "1\n2", "1\r\n2\r\ntwo\r\n", ""},
		{"deeper than quoted", "\tif x {\n\t\treturn 2\n\t}\n", "    if x {\n        return 2", "    if x {\n        if y {\n            return 3\n        }", "\tif x {\n\t\tif y {\n\t\t\treturn 3\n\t\t}\n\t}\n", "without regard"},
		{"deeper, one line quoted", "\t\treturn 2\n", "        return 2", "        if y {\n            return 3\n        }", "\t\tif y {\n\t\t\treturn 3\n\t\t}\n", "without regard"},
		{"less deep than quoted", "\t\tone\n", "        one", "        one\n    two", "\t\tone\n\ttwo\n", "without regard"},
		{"other width", "def f():\n    if x:\n        go()\n", "  if x:\n    go()", "  if x:\n    if y:\n      go()", "def f():\n    if x:\n        if y:\n            go()\n", "without regard"},
		{"tabs for spaces", "    if x:\n        go()\n", "\tif x:\n\t\tgo()", "\tif x:\n\t\tif y:\n\t\t\tgo()", "    if x:\n        if y:\n            go()\n", "without regard"},
		{"tabs for spaces, one line", "    go()\n", "\tgo()", "\tif y:\n\t\tgo()", "    if y:\n        go()\n", "without regard"},
		{"two spaces for tabs", "\tif x:\n\t\tgo()\n", "if x:\n  go()", "if x:\n  if y:\n    go()", "\tif x:\n\t\tif y:\n\t\t\tgo()\n", "without regard"},
		{"tabs elsewhere", "one() { \n}\ntwo() {\n\tx\n}\n", "one() {\n}", "one() {\n    y\n}", "one() {\n\ty\n}\ntwo() {\n\tx\n}\n", "without regard"},
		{"quoted flat", "\tif x {\n\t\treturn 2\n\t}\n", "if x {\nreturn 2\n}", "if x {\nreturn 3\n}", "\tif x {\n\t\treturn 3\n\t}\n", "without regard"},
		{"removed loosely", "\tone\n\ttwo\n", "  one", "", "\ttwo\n", "without regard"},
		{"other line endings", "one\r\ntwo\r\nthree\r\n", "one\ntwo", "1\n2\n3", "1\r\n2\r\n3\r\nthree\r\n", "without regard"},
		{"no ending on the last", "one\r\ntwo", "one\ntwo", "1\n2", "1\r\n2", "without regard"},
		{"removed with the line break before it", "one\r\ntwo\r\nthree\r\n", "\ntwo", "", "one\r\nthree\r\n", ""},
		{"a blank line before", "a\n\n  b\n", "\n    b", "\n    c", "a\n\n  c\n", "without regard"},
		{"blank lines after", "a\n  b\n\nz\n", "    b\n\n", "    c\n\n", "a\n  c\n\nz\n", "without regard"},
		{"numbers that belong, loosely", "1\tapple\n2\tbanana\n", "1\tapple \n2\tbanana", "1\tpear\n2\tbanana", "1\tpear\n2\tbanana\n", "without regard"},
		{"a blank line inside", file, "  return 2\n}", "  return 3\n\n  more()\n}", strings.Replace(file, "return 2", "return 3\n\n\t\tmore()", 1), "without regard"},
		{"from the line break on", "one\r\ntwo\r\n", "\ntwo", "\n2\n3", "one\r\n2\r\n3\r\n", ""},
	} {
		replaced, err := Replace(test.text, test.old, test.new)

		if err != nil || replaced.Text != test.expected || !strings.Contains(replaced.Note, test.note) || (test.note == "") != (replaced.Note == "") {
			t.Errorf("%s: %v\ngot      %q\nexpected %q\nnote %q", test.name, err, replaced.Text, test.expected, replaced.Note)
		}
	}
}

func TestReplaceRefuses(t *testing.T) {
	many := strings.Repeat("same\n", 9)

	for _, test := range []struct {
		text, old, new string
		words          []string
	}{
		{many, "same", "new", []string{"9 times", "line 1, 2, 3, 4, 5 and more", "more of the lines"}},
		{"a\nx\nb\nx\n", "\nx", "y", []string{"2 times, at line 1, 3."}},
		{"}\n}\n}\n", "}\n}", "x", []string{"2 times, at line 1, 2."}},
		{"\tsame\nb\n  same\n", "    same", "x", []string{"2 times, at line 1, 3."}},
		{"text", " \n", "x", []string{"is empty"}},
		{"text", "text", "text", []string{"nothing would change"}},
		{"a\nfunc read(path string) error {\nb\n", "func read(file string) error {", "x", []string{"not there", "closest lines are below", "2\tfunc read(path string) error {"}},
		{"a\nb\n", "nothing like it", "x", []string{"not there. Copy it exactly"}},
		{"\tif x {\n\t\treturn 2\n\t}\n", "if x {\nreturn 2\n}", "if x {\nif y {\nreturn 3\n}\n}", []string{"indentation", "2\t\t\treturn 2"}},
		{"", "word", "x", []string{"not there"}},
		{"a\n", "12\t\n", "x", []string{"not there"}},
		{"\tif x {\n\t\treturn 2\n\t}\n", "if x {\nreturn 2\n}", "if x {\n  return 2\n}", []string{"nothing would change"}},
		{"5 x\n", "5\t5 x", "6\t5 x", []string{"nothing would change"}},
		{strings.Repeat(" ", 2000) + "one\n", "\tone", "\tone\n\ttwo", []string{"other indentation"}},
		{"a\n" + strings.Repeat(" ", 900) + "b\n", "\ta\n\t\tb", "\ta\n\t\t\tb", []string{"other indentation"}},
	} {
		_, err := Replace(test.text, test.old, test.new)
		expectError(t, err, test.words...)
	}
}

func TestReplacementBlock(t *testing.T) {
	replaced, _ := Replace("1\n2\n3\n4\n5\n6\n7\n", "4\n", "four\nand more\n")

	if block := replaced.Block(); block.Text != "2\n3\nfour\nand more\n5\n6" || block.FirstLine != 2 {
		t.Errorf("%+v", block)
	}

	replaced, _ = Replace("only\n", "only\n", "")

	if block := replaced.Block(); block.Text != "" {
		t.Errorf("%+v", block)
	}
}

// Whatever is quoted, only the part that matches may change.
func FuzzReplace(f *testing.F) {
	f.Add("\tone\r\n\ttwo\n", " one", "x\ny")
	f.Add("1\ta\n", "1\ta", "2\tb")
	f.Add(" gne\r one\r\n two\n", " one", "\n\nx") // a lone \r before the new line break

	f.Fuzz(func(t *testing.T, text, old, new string) {
		replaced, err := Replace(text, old, new)

		if err != nil {
			return
		}

		if lines := strings.Count(replaced.Text, "\n") + 1; replaced.FirstLine < 1 || replaced.LastLine < replaced.FirstLine || replaced.LastLine > lines {
			t.Errorf("lines %d-%d of %d", replaced.FirstLine, replaced.LastLine, lines)
		}

		// As it was sent, or with the line endings of the text.
		withReturns := strings.ReplaceAll(withoutReturns(new), "\n", "\r\n")
		allowed := []string{strings.Replace(text, old, new, 1), strings.Replace(text, old, withReturns, 1), strings.Replace(text, "\r"+old, withReturns, 1)}

		if replaced.Note == "" && !slices.Contains(allowed, replaced.Text) {
			t.Errorf("got %q", replaced.Text)
		}

		replaced.Block()
	})
}

// ------------------------------------------------------- Cache and on demand

func TestCache(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cache := NewCache(10, func(text string) int { return len(text) })

		expect := func(key, expected string, age time.Duration) {
			t.Helper()

			if value, found, isFound := cache.Get(key); value != expected || found != age || isFound != (expected != "") {
				t.Errorf("%s: got %q, %s", key, value, found)
			}
		}

		cache.Put("a", "1234", time.Hour)
		cache.Put("b", "1234", time.Minute)
		time.Sleep(time.Second)
		expect("a", "1234", time.Second)

		cache.Put("c", "1", time.Hour) // b was not used for longer
		expect("b", "", 0)
		expect("a", "1234", time.Second)

		cache.Put("a", "too long for it", time.Hour)
		expect("a", "", 0)

		cache.Put("d", "1", time.Second)
		cache.Get("c")
		cache.Get("d")
		time.Sleep(time.Second)
		cache.Put("e", "12345", time.Hour) // d has expired, so c stays
		expect("c", "1", 2*time.Second-time.Second)
		expect("d", "", 0)

		cache.Remove("c")
		cache.Remove("c")
		expect("c", "", 0)

		if cache.used != 6 || cache.order.Len() != 1 || len(cache.entries) != 1 {
			t.Errorf("%d bytes used by %d", cache.used, cache.order.Len())
		}
	})
}

type engine struct{ isDead, isStopped atomic.Bool }

func newEngine(engines *[]*engine) *OnDemand[*engine] {
	return &OnDemand[*engine]{
		IdleTime: time.Minute,
		IsAlive:  func(engine *engine) bool { return !engine.isDead.Load() },
		Start: func(ctx context.Context) (*engine, error) {
			time.Sleep(time.Second)
			*engines = append(*engines, &engine{})

			return (*engines)[len(*engines)-1], ctx.Err()
		},
		Stop: func(engine *engine) {
			if engine.isStopped.Swap(true) {
				panic("stopped twice")
			}
		},
	}
}

func TestOnDemand(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var engines []*engine
		onDemand := newEngine(&engines)
		ctx := context.Background()
		var group sync.WaitGroup

		use := func(seconds int) {
			expectError(t, onDemand.Use(ctx, func(engine *engine) error {
				for range seconds {
					time.Sleep(time.Second)

					if engine.isStopped.Load() {
						t.Error("stopped while in use")
					}
				}

				return nil
			}))
		}

		// Shared by calls at once, and kept while one of them runs.
		started := time.Now()
		group.Go(func() { use(300) })
		group.Go(func() { use(1) })
		group.Wait()

		if took := time.Since(started); len(engines) != 1 || took != 301*time.Second {
			t.Error(len(engines), took)
		}

		// Each use starts the idle time again.
		time.Sleep(59 * time.Second)
		use(0)
		time.Sleep(59 * time.Second)
		synctest.Wait()

		if engines[0].isStopped.Load() {
			t.Error("stopped too early")
		}

		time.Sleep(2 * time.Second)
		synctest.Wait()

		if !engines[0].isStopped.Load() {
			t.Error("not stopped when idle")
		}

		// A dead one is replaced at once, and stopped by its last user.
		group.Go(func() {
			onDemand.Use(ctx, func(engine *engine) error {
				time.Sleep(10 * time.Second)
				engine.isDead.Store(true)
				time.Sleep(10 * time.Second)

				if engine.isStopped.Load() {
					t.Error("a dead one was stopped while in use")
				}

				return nil
			})
		})

		time.Sleep(15 * time.Second)
		use(0)
		group.Wait()

		if len(engines) != 3 || !engines[1].isStopped.Load() || engines[2].isStopped.Load() {
			t.Errorf("%d engines, or the wrong one was stopped", len(engines))
		}

		expectError(t, onDemand.Use(ctx, func(*engine) error { return errors.New("from the work") }), "from the work")

		onDemand.Close()
		onDemand.Close()

		if !engines[2].isStopped.Load() {
			t.Error("not stopped by Close")
		}

		expectError(t, onDemand.Use(ctx, nil), "was stopped", "tell the user")
	})
}

// The idle time may run out just as the next call comes in.
func TestOnDemandUsedAtTheLastMoment(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var engines []*engine
		onDemand := newEngine(&engines)
		onDemand.IsAlive = func(*engine) bool { time.Sleep(2 * time.Second); return true }

		use := func() {
			expectError(t, onDemand.Use(context.Background(), func(*engine) error { time.Sleep(time.Second); return nil }))
		}

		use()
		time.Sleep(59 * time.Second)
		use()

		if engines[0].isStopped.Load() {
			t.Error("stopped although it was just used")
		}

		onDemand.Close()
	})
}

func TestOnDemandWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var engines []*engine
		onDemand := newEngine(&engines)
		onDemand.OneAtATime = true
		var group sync.WaitGroup
		users := 0

		for range 5 {
			group.Go(func() {
				onDemand.Use(context.Background(), func(*engine) error {
					if users++; users > 1 {
						t.Error("used by two at once")
					}

					time.Sleep(time.Second)
					users--

					return nil
				})
			})
		}

		time.Sleep(2500 * time.Millisecond)
		ctx, stop := context.WithTimeout(context.Background(), time.Second/10)
		defer stop()

		expectError(t, onDemand.Use(ctx, nil), "deadline")
		group.Wait()

		// Closing waits for the one that uses it to stop it.
		group.Go(func() {
			onDemand.Use(context.Background(), func(engine *engine) error {
				time.Sleep(time.Second)

				if engine.isStopped.Load() {
					t.Error("stopped while in use")
				}

				return nil
			})
		})

		synctest.Wait()
		onDemand.Close()
		group.Wait()

		if len(engines) != 1 || !engines[0].isStopped.Load() {
			t.Error(fmt.Sprint(len(engines)), "engines, or not stopped")
		}

		// A failed start leaves nothing behind.
		onDemand = newEngine(&engines)
		ctx, stop = context.WithTimeout(context.Background(), time.Second/2)
		defer stop()

		expectError(t, onDemand.Use(ctx, nil), "deadline")
		expectError(t, onDemand.Use(context.Background(), func(*engine) error { return nil }))
		onDemand.Close()
	})
}
