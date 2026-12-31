package aieval

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

func (s Store) Show(id string, quarantined bool) ([]StoredRun, error) {
	var ids []string
	if id != "" {
		ids = []string{id}
	}
	selected, err := s.selectRuns(ids, quarantined)
	for i := range selected {
		selected[i].Run, _ = selected[i].withoutPrivate()
	}
	return selected, err
}

func (s Store) selectRuns(ids []string, quarantined bool) ([]StoredRun, error) {
	for _, id := range ids {
		if !validID.MatchString(id) {
			return nil, errors.New("invalid evaluation run ID. Use an ID listed by dot ai eval show")
		}
	}
	if err := s.checkHome(); err != nil {
		return nil, err
	}
	set, err := s.loadSet(quarantined)
	if err != nil {
		return nil, err
	}
	selected := make([]StoredRun, 0, len(set))
	if len(ids) == 0 {
		for _, r := range set {
			selected = append(selected, r)
		}
	} else {
		seen := make(map[string]bool)
		for _, id := range ids {
			r, found := set[id]
			if !found {
				return nil, fmt.Errorf("evaluation run %s is absent from the selected set. List runs with dot ai eval show or dot ai eval show --quarantined", id)
			}
			if !seen[id] {
				selected = append(selected, r)
				seen[id] = true
			}
		}
	}
	slices.SortFunc(selected, func(a, b StoredRun) int { return strings.Compare(a.ID, b.ID) })
	return selected, nil
}

func (s Store) Export(ids []string, quarantined, includePrivate bool) ([]byte, int, error) {
	selected, err := s.selectRuns(ids, quarantined)
	if err != nil {
		return nil, 0, err
	}
	doc := Document{Schema: Schema, Runs: make([]Run, 0, len(selected))}
	var omitted int
	var refused []string
	for _, record := range selected {
		run := record.Run
		if !includePrivate {
			if len(record.Reasons) == 1 && record.Reasons[0] == privateChecksumMismatch {
				refused = append(refused, run.ID)
				continue
			}
			var removed int
			run, removed = run.withoutPrivate()
			omitted += removed
		}
		doc.Runs = append(doc.Runs, run)
	}
	if len(refused) > 0 {
		return nil, 0, fmt.Errorf("cannot preserve private-checksum quarantine for %s without private content. Add --include-private", strings.Join(refused, ", "))
	}
	data, err := CanonicalJSON(doc, true)
	if err != nil {
		return nil, 0, errors.New("cannot encode the evaluation export. Check the evaluation store records")
	}
	return data, omitted, nil
}

func (r Run) Incomplete() bool {
	return (len(r.Cases) == 0 && len(r.Totals) == 0) ||
		slices.ContainsFunc(r.Cases, func(c Case) bool { return c.Status == "missing" })
}

func (r Run) Aggregate(total Total) bool {
	count, _ := countCases(r.Cases, total)
	return count == 0
}

// CheckExportPath checks for an existing destination and a missing parent
// without creating anything.
func CheckExportPath(path, artifact string) error {
	if _, err := os.Lstat(path); err == nil {
		return errors.New(artifact + " already exists. Choose a new --output path")
	} else if !os.IsNotExist(err) {
		return errors.New("cannot inspect " + artifact + ". Check its parent directory and permissions")
	}
	if info, err := os.Stat(exportParent(path)); err != nil || !info.IsDir() {
		return errors.New("cannot write " + artifact + ": its parent directory is missing or cannot be read. Create the directory or choose another --output path")
	}
	return nil
}

// exportParent keeps the path as written. For a/link/../f the kernel uses the
// parent of the link's target, where filepath.Dir would give a.
func exportParent(path string) string {
	dir, _ := filepath.Split(path)
	if dir == "" {
		return "."
	}
	return dir
}

// WriteExport publishes an evaluation document exclusively.
func WriteExport(path string, data []byte) error {
	return WriteExportAs(path, data, "evaluation output")
}

// PublishedError names an artifact that was written before the error. A caller
// must not report it as refused.
type PublishedError string

func (e PublishedError) Error() string { return "wrote " + string(e) }

// UncertainError names an artifact whose link may have been made but cannot
// be checked. A caller must report it as neither written nor refused.
type UncertainError string

func (e UncertainError) Error() string {
	return string(e) + " may have been written, but the --output path cannot be checked. Verify that you have search permission on the output directory and check whether the file exists before you retry"
}

// uncertainFile is an UncertainError whose output path can be read: the check
// of the written file is what failed.
type uncertainFile struct{ UncertainError }

func (e uncertainFile) Error() string {
	return string(e.UncertainError) + " may have been written: the file this command wrote cannot be checked any more. Check the --output path before you retry"
}

func (e uncertainFile) Unwrap() error { return e.UncertainError }

// WriteExportAs names the artifact in errors. Link makes the existence
// check atomic with publication, including against dangling links.
// An error after publication holds a PublishedError.
//
// Another process that can write to the directory can put its own file under
// the temporary name. A descriptor of the written file stays open until that
// name is gone, and decides what is linked, what the output holds and what is
// removed: a closed file can give its number to the next one.
func WriteExportAs(path string, data []byte, artifact string) (err error) {
	if err := CheckExportPath(path, artifact); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(exportParent(path), ".dot-eval-*")
	if err != nil {
		return errors.New("cannot prepare " + artifact + ". Check its parent directory and permissions")
	}
	own := tmp
	defer func() {
		removeErr := removeTemp(own, tmp.Name())
		_ = own.Close()
		if removeErr == nil {
			return
		}
		if err == nil {
			err = PublishedError(artifact)
		}
		left := "cannot remove a temporary file from its directory. Delete " + filepath.Base(tmp.Name()) + " there"
		if errors.Is(removeErr, errTempUnchecked) {
			left = "cannot check a temporary file in its directory, so it was left there. Check that you have search permission on the directory and verify who owns " + filepath.Base(tmp.Name()) + " before you delete anything"
		}
		err = errors.Join(err, errors.New(left))
	}()
	if !setPrivate(tmp) {
		return errors.New("cannot set mode 0600 on " + artifact + ". Choose an --output path on a file system that supports file modes")
	}
	// After the mode: a umask can keep the read bit from the new file.
	read, err := reopen(tmp)
	if err != nil {
		return errors.New("cannot prepare " + artifact + ": its temporary file cannot be read back or was replaced. Check that no other program writes to the directory and retry")
	}
	own = read
	_, err = tmp.Write(data)
	closeErr := tmp.Close()
	if err != nil || closeErr != nil {
		return errors.New("cannot write " + artifact + ". Check disk space and permissions")
	}
	return publish(own, tmp.Name(), path, artifact)
}

// file is the part of an open file that tells which file it is.
type file interface {
	Stat() (os.FileInfo, error)
}

// reopen gives a read-only descriptor of the file behind f, which outlives
// the close that reports a failed write. The name can hold a pipe or a link
// of another process by now: O_NONBLOCK keeps a pipe without a writer from
// holding the open, and O_NOFOLLOW keeps the open from following the link.
func reopen(f *os.File) (*os.File, error) {
	read, err := os.OpenFile(f.Name(), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	first, err := f.Stat()
	if err == nil {
		var second os.FileInfo
		if second, err = read.Stat(); err == nil && !os.SameFile(first, second) {
			err = errors.New("the name holds another file")
		}
	}
	if err != nil {
		_ = read.Close()
		return nil, err
	}
	return read, nil
}

// errTempUnchecked marks a temporary name that could not be compared with the
// written file, so no removal was tried.
var errTempUnchecked = errors.New("temporary file not checked")

// removeTemp removes name while it holds the file of own. A name that is gone,
// or that holds the file of another process, is left.
// ponytail: the name can still change hands between the comparison and the
// removal, and a file put there in that window is removed. No call removes a
// file by its descriptor; take one up here if the supported platforms gain it.
func removeTemp(own file, name string) error {
	at, err := os.Lstat(name)
	if os.IsNotExist(err) {
		return nil
	}
	var mine os.FileInfo
	if err == nil {
		mine, err = own.Stat()
	}
	if err != nil {
		return errors.Join(errTempUnchecked, err)
	}
	if !os.SameFile(mine, at) {
		return nil
	}
	if err := os.Remove(name); !os.IsNotExist(err) {
		return err
	}
	return nil
}

// publish links path to tmp while tmp still holds the file of own.
func publish(own file, tmp, path, artifact string) error {
	at, err := os.Lstat(tmp)
	mine, ownErr := own.Stat()
	if ownErr != nil || err != nil && !os.IsNotExist(err) {
		return errors.New("cannot publish " + artifact + ": its temporary file cannot be checked, so nothing was published. Check the permissions of its directory and retry")
	}
	if err != nil || !os.SameFile(mine, at) {
		return errors.New("cannot publish " + artifact + ": its temporary file is gone or was replaced while the output was written, so nothing was published. Check that no other program writes to the directory and retry")
	}
	return checkLink(own, path, artifact, link(tmp, path))
}

// link is replaced in tests: nothing else lets a test act between the write
// and the link, as another process can.
var link = os.Link

// checkLink turns the result of linking path into the error of the export.
// A network file system can make the link and lose the reply, or repeat the
// request and find its own link there, and the temporary name can change hands
// right before the link, so the file under path decides, also after a link
// that reported no error. Another file under path can belong to a program
// that wrote there after the link, so no message says to delete it unseen.
func checkLink(own file, path, artifact string, err error) error {
	info, pathErr := os.Lstat(path)
	mine, ownErr := own.Stat()
	if pathErr == nil && ownErr == nil && os.SameFile(mine, info) {
		return nil
	}
	// Only a missing path, or two files that differ, rule out the own link.
	if pathErr != nil && !os.IsNotExist(pathErr) {
		return UncertainError(artifact)
	}
	if pathErr == nil && ownErr != nil {
		return uncertainFile{UncertainError(artifact)}
	}
	// Two files that differ. A link that reported "exists" found that file
	// there. After any other result, also a link that took effect on a replaced
	// temporary file and lost its reply, nothing says whose file it is.
	if pathErr == nil && !os.IsExist(err) {
		return errors.New("cannot publish " + artifact + ": the --output path now holds a file this command did not write. Its temporary file was replaced while the output was written, or another program wrote that path. Check whose file it is before you delete it, then retry or choose a new --output path")
	}
	if err == nil {
		return errors.New("cannot publish " + artifact + ": the output was removed right after it was written. Check that no other program writes to the directory and retry")
	}
	if os.IsExist(err) {
		return errors.New(artifact + " already exists. Choose a new --output path")
	}
	if os.IsNotExist(err) {
		return errors.New("cannot publish " + artifact + ": its temporary file or its directory was removed while the output was written, so nothing was published. Check for another program that changes the directory, then retry")
	}
	return errors.New("cannot publish " + artifact + ": its directory cannot be written or its file system has no hard links. Choose another --output path")
}

// setPrivate sets mode 0600 and reads it back. CreateTemp asks for 0600, but
// the umask can take bits away, and some mounts report success and keep the
// mode of the mount.
func setPrivate(f interface {
	Chmod(os.FileMode) error
	Stat() (os.FileInfo, error)
}) bool {
	if f.Chmod(0o600) != nil {
		return false
	}
	info, err := f.Stat()
	return err == nil && info.Mode().Perm() == 0o600
}

// SameDir reports whether both paths exist and name one directory.
func SameDir(a, b string) bool {
	first, err := os.Stat(a)
	if err != nil {
		return false
	}
	second, err := os.Stat(b)
	return err == nil && os.SameFile(first, second)
}

// AcceptedChecksums returns the checksum of each accepted run by ID. It
// reads only the accepted set; a read failure is returned so callers can
// treat evidence status as unreadable without failing their own command.
func (s Store) AcceptedChecksums() (map[string]string, error) {
	if err := s.checkHome(); err != nil {
		return nil, err
	}
	set, err := s.loadSet(false)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(set))
	for id, r := range set {
		out[id] = r.Checksum
	}
	return out, nil
}
