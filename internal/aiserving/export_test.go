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
