package aieval

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
	return string(e) + " may have been written: its directory cannot be read any more. Check the --output path before you retry"
}

// WriteExportAs names the artifact in errors. Link makes the existence
// check atomic with publication, including against dangling links.
// An error after publication holds a PublishedError.
func WriteExportAs(path string, data []byte, artifact string) (err error) {
	if err := CheckExportPath(path, artifact); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(exportParent(path), ".dot-eval-*")
	if err != nil {
		return errors.New("cannot prepare " + artifact + ". Check its parent directory and permissions")
	}
	defer func() {
		if removeErr := os.Remove(tmp.Name()); removeErr == nil || os.IsNotExist(removeErr) {
			return
		}
		if err == nil {
			err = PublishedError(artifact)
		}
		err = errors.Join(err, errors.New("cannot remove a temporary file from its directory. Delete "+filepath.Base(tmp.Name())+" there"))
	}()
	if !setPrivate(tmp) {
		_ = tmp.Close()
		return errors.New("cannot set mode 0600 on " + artifact + ". Choose an --output path on a file system that supports file modes")
	}
	_, err = tmp.Write(data)
	closeErr := tmp.Close()
	if err != nil || closeErr != nil {
		return errors.New("cannot write " + artifact + ". Check disk space and permissions")
	}
	return checkLink(tmp.Name(), path, artifact, link(tmp.Name(), path))
}

// link is replaced in tests: nothing else lets a test act between the write
// and the link, as another process can.
var link = os.Link

// checkLink turns the result of linking path to tmp into the error of the
// export. A network file system can make the link and lose the reply, or repeat
// the request and find its own link there, so the file decides.
func checkLink(tmp, path, artifact string, err error) error {
	if err == nil {
		return nil
	}
	info, pathErr := os.Lstat(path)
	own, tmpErr := os.Lstat(tmp)
	if pathErr == nil && tmpErr == nil && os.SameFile(own, info) {
		return nil
	}
	// Only a missing path, or two files that differ, rule out the own link.
	if pathErr != nil && !os.IsNotExist(pathErr) || pathErr == nil && tmpErr != nil {
		return UncertainError(artifact)
	}
	if os.IsExist(err) {
		return errors.New(artifact + " already exists. Choose a new --output path")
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
