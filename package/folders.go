package tools

import (
	"cmp"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

const (
	maxLinks     = 40   // on one path, as links can lead to each other
	maxPathBytes = 4096 // the most Linux takes

	// How much is looked through for a name the model may have meant.
	maxSearchedEntries = 20000
	maxSuggestions     = 3
)

// Folders limits a command to some folders and what is in them.
type Folders struct {
	// NoLinks refuses every path through a link, also one that stays inside,
	// so that a path is always what it says. Set it before the first use.
	NoLinks bool

	folders []folder
	denied  []string
}

type folder struct {
	path string // absolute, without links
	root *os.Root
}

// Place is a path that may be used. Use it through Root, which refuses to
// leave the folder even when a link changes after the check.
type Place struct {
	Root *os.Root
	Name string // within Root

	Path string // to show: relative in the first folder, absolute in others
	Full string // absolute, such as for a program that is run
}

// OpenFolders opens the folders that may be used. Relative paths start at the
// first. What is denied stays closed with everything in it:
//
//	.git, *.pem     anything with that name
//	config/private  that path, in each folder
//
// Capitals make no difference, as they make none on some systems. A folder in
// paths is open even when its own name is denied.
func OpenFolders(paths []string, denied ...string) (*Folders, error) {
	if len(paths) == 0 {
		return nil, errors.New("there are no folders to open")
	}

	folders := &Folders{}

	for _, pattern := range denied {
		clean := strings.ToLower(path.Clean(strings.TrimPrefix(filepath.ToSlash(pattern), "**/")))
		_, err := path.Match(clean, "")

		// ** would match less than it seems to, and leave something open.
		if err != nil || strings.Contains(clean, "**") || !filepath.IsLocal(filepath.FromSlash(clean)) || clean == "." {
			return nil, fmt.Errorf("cannot deny %q: it must be a name or a path within the folders, where * stands for a part of a name", pattern)
		}

		folders.denied = append(folders.denied, clean)
	}

	for _, given := range paths {
		absolute, err := filepath.Abs(given)

		if err != nil {
			return nil, errors.Join(err, folders.Close())
		}

		visited, err := follow(absolute)

		if err != nil {
			return nil, errors.Join(err, folders.Close())
		}

		root, err := os.OpenRoot(visited[len(visited)-1])

		if err != nil {
			return nil, errors.Join(err, folders.Close())
		}

		folders.folders = append(folders.folders, folder{path: root.Name(), root: root})
	}

	return folders, nil
}

// Close closes the folders. Their places cannot be used after it.
func (folders *Folders) Close() error {
	var problems []error

	for _, folder := range folders.folders {
		problems = append(problems, folder.root.Close())
	}

	return errors.Join(problems...)
}

// Find returns the place a path leads to, which may not exist yet. Links are
// followed, unless NoLinks is set, and must not lead out of the folders or to
// what is denied. A path of 4096 bytes or more is refused.
func (folders *Folders) Find(given string) (Place, error) {
	return folders.find(given, false)
}

// FindEntry is Find for a command that moves or deletes: a link is the link
// itself, and a folder must not hold anything denied, which would go with it.
// The opened folders themselves are refused.
func (folders *Folders) FindEntry(given string) (Place, error) {
	place, err := folders.find(given, true)

	if err != nil {
		return Place{}, err
	}

	for _, folder := range folders.folders {
		if _, isInside := within(place.Full, folder.path); isInside {
			return Place{}, &Problem{What: given + " is or holds a folder these tools work in, and must stay", Next: "Move or delete what is in it instead"}
		}
	}

	// Only a folder holds anything. A link to one does not.
	if info, err := place.Root.Lstat(place.Name); err != nil || !info.IsDir() {
		return place, nil
	}

	err = fs.WalkDir(place.Root.FS(), filepath.ToSlash(place.Name), func(name string, _ fs.DirEntry, err error) error {
		if err == nil && folders.isDenied(filepath.Join(place.Root.Name(), filepath.FromSlash(name))) {
			return &Problem{What: fmt.Sprintf("%s holds %s, which is closed to these tools", given, name), Next: "Move or delete the other things in it one by one"}
		}

		return err
	})

	if err != nil {
		return Place{}, folders.Problem(given, err)
	}

	return place, nil
}

func (folders *Folders) find(given string, isEntry bool) (Place, error) {
	if strings.ContainsRune(given, 0) {
		return Place{}, &Problem{What: "the path holds a zero byte", Next: "Give a plain path"}
	}

	// Cleaned first, so that what is checked is also what is used.
	full := filepath.Clean(given)

	if !filepath.IsAbs(full) {
		full = filepath.Join(folders.folders[0].path, full)
	}

	followed := full

	if isEntry {
		followed = filepath.Dir(full)
	}

	visited, err := follow(followed)
	hasLink := err == nil && visited[len(visited)-1] != followed

	if err != nil {
		return Place{}, &Problem{What: fmt.Sprintf("%s cannot be followed: %v", shorten(given), err), Next: "Use another path"}
	}

	if isEntry {
		visited = append(visited, filepath.Join(visited[len(visited)-1], filepath.Base(full)))
	}

	place, isFound := folders.placeOf(visited[len(visited)-1])

	// Whether it exists is not said, as that is not for these tools to tell.
	if !isFound {
		var open []string

		for _, folder := range folders.folders {
			open = append(open, folder.path)
		}

		return Place{}, &Problem{What: given + " is outside the folders these tools may use", Next: "Use a path in " + strings.Join(open, " or ")}
	}

	// A link with a denied name is as closed as a file with one.
	for _, step := range visited {
		// What leads to a folder that was opened is no reason to close it.
		if _, isAbove := within(step, place.Root.Name()); isAbove {
			continue
		}

		if folders.isDenied(step) {
			return Place{}, &Problem{What: given + " is closed to these tools", Next: "Do without it, or tell the user"}
		}
	}

	if hasLink && folders.NoLinks {
		return Place{}, &Problem{What: given + " goes through a link, which these tools do not follow", Next: "Use " + place.Path}
	}

	return place, nil
}

// placeOf returns the place of an absolute path without links. When folders
// hold each other, the innermost counts.
func (folders *Folders) placeOf(full string) (Place, bool) {
	var place Place
	longest := -1

	for index, folder := range folders.folders {
		name, isInside := within(folder.path, full)

		if !isInside || len(folder.path) <= longest {
			continue
		}

		longest = len(folder.path)
		place = Place{Root: folder.root, Name: name, Path: full, Full: full}

		if index == 0 {
			place.Path = filepath.ToSlash(name)
		}
	}

	return place, longest >= 0
}

// within returns the path as seen from a folder that holds it, or is it.
func within(folder, full string) (string, bool) {
	name, err := filepath.Rel(folder, full)

	return name, err == nil && filepath.IsLocal(name)
}

// isDenied tells whether an absolute path without links is itself denied.
// Being in a denied folder does not count, so whoever asks has to ask for
// every folder on the way too.
func (folders *Folders) isDenied(full string) bool {
	// One that was opened is open, whatever it is called.
	if slices.ContainsFunc(folders.folders, func(folder folder) bool { return folder.path == full }) {
		return false
	}

	// Folders can hold each other, and a denied path counts in each of them.
	return slices.ContainsFunc(folders.folders, func(folder folder) bool {
		name, isInside := within(folder.path, full)
		name = strings.ToLower(filepath.ToSlash(name))

		return isInside && slices.ContainsFunc(folders.denied, func(pattern string) bool {
			if !strings.Contains(pattern, "/") {
				return matches(pattern, path.Base(name))
			}

			return matches(pattern, name)
		})
	})
}

func matches(pattern, name string) bool {
	isMatch, _ := path.Match(pattern, name) // checked when it was opened

	return isMatch
}

// follow returns every path passed on the way to where an absolute path
// leads, which comes last. It goes on where nothing exists, unlike
// filepath.EvalSymlinks, so that a new file and a broken link have a place.
func follow(full string) ([]string, error) {
	separator := string(filepath.Separator)
	top := filepath.VolumeName(full) + separator
	current := top
	visited := []string{top}
	rest := strings.Split(strings.TrimPrefix(full, top), separator)

	for links := 0; len(rest) > 0; {
		part := rest[0]
		rest = rest[1:]

		switch part {
		case "", ".":
			continue
		case "..":
			current = filepath.Dir(current)
			visited = append(visited, current)
			continue
		}

		next := filepath.Join(current, part)
		visited = append(visited, next)
		target, err := os.Readlink(next)

		// Whether this is a link cannot be told, but it may still be opened
		// through a Root, which goes one step at a time.
		if len(next) >= maxPathBytes || errors.Is(err, syscall.ENAMETOOLONG) {
			return nil, errors.New("it is too long")
		}

		if err != nil { // no link, or nothing there
			current = next
			continue
		}

		if links++; links > maxLinks {
			return nil, errors.New("too many links")
		}

		if filepath.IsAbs(target) {
			current = filepath.VolumeName(target) + separator
			target = strings.TrimPrefix(target, current)
			visited = append(visited, current)
		}

		rest = append(strings.Split(filepath.FromSlash(target), separator), rest...)

		// The link's folder is where the path is now, should it end here.
		visited = append(visited, current)
	}

	return visited, nil
}

// Read reads a regular file, and refuses one larger than maxBytes. It also
// refuses a pipe or a device, which could keep a command waiting forever, and a
// file that is replaced while it is opened.
func (folders *Folders) Read(given string, maxBytes int64) ([]byte, Place, error) {
	place, err := folders.Find(given)

	if err != nil {
		return nil, Place{}, err
	}

	// Find has followed all links, so one that is here now is new.
	info, err := place.Root.Lstat(place.Name)

	switch {
	case err != nil:
		return nil, place, folders.Problem(given, err)
	case info.IsDir():
		return nil, place, &Problem{What: given + " is a folder, not a file", Next: "Give the path of a file in it"}
	case !info.Mode().IsRegular():
		return nil, place, &Problem{What: given + " is a pipe or a device, not a file", Next: "Use another path"}
	}

	// A pipe may have come in its place meanwhile, which must not block this,
	// or a link to what is denied.
	file, err := place.Root.OpenFile(place.Name, os.O_RDONLY|syscall.O_NONBLOCK, 0)

	if err != nil {
		return nil, place, folders.Problem(given, err)
	}

	defer file.Close()

	if opened, err := file.Stat(); err != nil || !os.SameFile(info, opened) {
		return nil, place, &Problem{What: given + " was replaced while it was opened", Next: "Try again"}
	}

	// Counted while reading, as the file may grow and some give no size.
	// Adding 1 to the largest number gives a negative one, hence the max.
	data, err := io.ReadAll(io.LimitReader(file, max(maxBytes, maxBytes+1)))

	if err != nil {
		return nil, place, folders.Problem(given, err)
	}

	if int64(len(data)) > maxBytes {
		return nil, place, &Problem{What: fmt.Sprintf("%s has %d bytes, and the most that can be read is %d", given, max(info.Size(), maxBytes+1), maxBytes), Next: "Use a command that looks at a part of it, or tell the user"}
	}

	return data, place, nil
}

// Write makes or replaces a file, with the folders it needs. The file is
// replaced in one step, so that it is never half written, and keeps its
// permissions. Other hard links to it keep the old content.
func (folders *Folders) Write(given string, data []byte) (Place, error) {
	place, err := folders.Find(given)

	if err != nil {
		return Place{}, err
	}

	permissions := fs.FileMode(0) // of a file that is there
	info, err := place.Root.Stat(place.Name)

	switch {
	case errors.Is(err, fs.ErrNotExist):
		err = place.Root.MkdirAll(filepath.Dir(place.Name), 0o755)
	case err != nil:
	case info.IsDir():
		err = &Problem{What: given + " is a folder, not a file", Next: "Give the path of a file in it"}
	case !info.Mode().IsRegular():
		err = &Problem{What: given + " is a pipe or a device, not a file", Next: "Use another path"}
	default:
		permissions = info.Mode().Perm()

		// Replacing needs no right to write the file itself, so that is
		// checked here.
		var file *os.File

		if file, err = place.Root.OpenFile(place.Name, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			file.Close()
		}
	}

	if err == nil {
		err = replaceFile(place, data, permissions)
	}

	if err != nil {
		return place, folders.Problem(given, err)
	}

	return place, nil
}

func replaceFile(place Place, data []byte, permissions fs.FileMode) error {
	temporary := filepath.Join(filepath.Dir(place.Name), ".writing-"+rand.Text())

	// From the start, or others could read a private file while it is written.
	file, err := place.Root.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_EXCL, cmp.Or(permissions, 0o644))

	if err != nil {
		return err
	}

	_, err = file.Write(data)

	if err == nil && permissions != 0 {
		err = file.Chmod(permissions)
	}

	// Otherwise the new name could reach the disk before the content.
	if err == nil {
		err = file.Sync()
	}

	if err = errors.Join(err, file.Close()); err == nil {
		err = place.Root.Rename(temporary, place.Name)
	}

	if err != nil {
		place.Root.Remove(temporary)
	}

	return err
}

// Walk visits a path and everything in it, except what is denied and links
// that lead to it. Other links are visited but not followed, or left out when
// NoLinks is set. It returns what was not looked at, for the result's
// NotCovered. An empty path is the first folder. visit may return fs.SkipDir
// and fs.SkipAll.
func (folders *Folders) Walk(ctx context.Context, given string, visit func(place Place, entry fs.DirEntry) error) ([]Omission, error) {
	start, err := folders.Find(cmp.Or(given, "."))

	if err != nil {
		return nil, err
	}

	if _, err := start.Root.Stat(start.Name); err != nil {
		return nil, folders.Problem(given, err)
	}

	var closed, unreadable, links []string

	err = fs.WalkDir(start.Root.FS(), filepath.ToSlash(start.Name), func(name string, entry fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		place, _ := folders.placeOf(filepath.Join(start.Root.Name(), filepath.FromSlash(name)))

		if err != nil {
			unreadable = append(unreadable, place.Path)
			return nil
		}

		if folders.isDenied(place.Full) {
			closed = append(closed, place.Path)

			if entry.IsDir() {
				return fs.SkipDir
			}

			return nil
		}

		if entry.Type()&fs.ModeSymlink != 0 {
			if folders.NoLinks {
				links = append(links, place.Path)
				return nil
			}

			info, err := place.Root.Stat(place.Name)

			// Root would open it, as it only refuses what is outside.
			if _, findError := folders.Find(place.Full); err == nil && findError != nil {
				closed = append(closed, place.Path)
				return nil
			}

			if err != nil || info.IsDir() {
				links = append(links, place.Path)
			}
		}

		return visit(place, entry)
	})

	var omissions []Omission

	for _, left := range []struct {
		paths []string
		what  string
	}{{closed, "closed to these tools"}, {unreadable, "that could not be read"}, {links, "behind a link"}} {
		if len(left.paths) > 0 {
			omissions = append(omissions, Omission{What: fmt.Sprintf("%d %s, such as %s", len(left.paths), left.what, left.paths[0])})
		}
	}

	return omissions, err
}

// Problem explains an error from using a path. For one that does not exist,
// it suggests what was probably meant.
func (folders *Folders) Problem(given string, err error) error {
	var problem *Problem

	switch {
	case err == nil || errors.As(err, &problem):
		return err

	case errors.Is(err, fs.ErrPermission):
		return &Problem{What: given + " cannot be opened: the user this runs as may not", Next: "Do without it, or tell the user"}

	case !errors.Is(err, fs.ErrNotExist):
		return &Problem{What: fmt.Sprintf("%s could not be used: %v", given, err), Next: "Do without it, or tell the user"}
	}

	next := "Check the name, or look at what is in its folder"

	if suggestions := folders.suggest(given); len(suggestions) > 0 {
		next = "Did you mean " + strings.Join(suggestions, " or ") + "?"
	}

	return &Problem{What: given + " does not exist", Next: next}
}

// suggest returns paths with the same name elsewhere, the least deep first,
// or else the closest name in the same folder.
func (folders *Folders) suggest(given string) []string {
	place, err := folders.Find(given)

	if err != nil {
		return nil
	}

	wanted := strings.ToLower(filepath.Base(place.Name))
	parent := path.Dir(filepath.ToSlash(place.Name))
	files := place.Root.FS()

	var found, siblings []string

	searched := 0

	for waiting := []string{"."}; len(waiting) > 0 && searched < maxSearchedEntries && len(found) < maxSuggestions; waiting = waiting[1:] {
		entries, _ := fs.ReadDir(files, waiting[0])
		searched += len(entries)

		for _, entry := range entries {
			name := path.Join(waiting[0], entry.Name())

			if folders.isDenied(filepath.Join(place.Root.Name(), filepath.FromSlash(name))) {
				continue
			}

			if strings.ToLower(entry.Name()) == wanted && len(found) < maxSuggestions {
				found = append(found, name)
			}

			if entry.IsDir() {
				waiting = append(waiting, name)
			}
		}
	}

	if len(found) == 0 {
		entries, _ := fs.ReadDir(files, parent)

		for _, entry := range entries {
			if !folders.isDenied(filepath.Join(place.Root.Name(), filepath.FromSlash(parent), entry.Name())) {
				siblings = append(siblings, entry.Name())
			}
		}

		if name := closest(wanted, siblings); name != "" {
			found = append(found, path.Join(parent, name))
		}
	}

	for index, name := range found {
		suggested, _ := folders.placeOf(filepath.Join(place.Root.Name(), filepath.FromSlash(name)))
		found[index] = suggested.Path
	}

	return found
}
