package aiserving

import "path/filepath"

// OnSave returns rt with a function that is called after each journal write.
// Each write is read back first: a journal that this package writes and then
// refuses would keep an operator from recovering.
func OnSave(rt Runtime, saved func()) Runtime {
	rt.saved = func() {
		if _, _, err := readJournal(filepath.Join(rt.Dir, journalFile)); err != nil {
			panic("the journal just written is refused")
		}
		if saved != nil {
			saved()
		}
	}
	return rt
}

// SetJournalOwner replaces the user who must own the journal, until the
// returned function is called.
func SetJournalOwner(uid int) func() {
	old := journalOwner
	journalOwner = func() int { return uid }
	return func() { journalOwner = old }
}

// FailJournalWrites makes each write of the journal fail with err, until the
// returned function is called.
func FailJournalWrites(err error) func() {
	old := writeJournal
	writeJournal = func(string, []byte) error { return err }
	return func() { writeJournal = old }
}

// ReadBack reads the journal in dir as a recovery does.
func ReadBack(dir string) error {
	_, _, err := readJournal(filepath.Join(dir, journalFile))
	return err
}

// SaveUnfitEntry tries to write an entry of host that the reader refuses.
func SaveUnfitEntry(dir, host string) error {
	j, err := openJournal(dir)
	if err != nil {
		return err
	}
	defer j.release()
	e, _ := j.find(host)
	e.Operations = nil // kept, but without its changes
	return j.save(e, func() error { return nil })
}
