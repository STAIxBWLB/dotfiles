package module

import (
	"bytes"
	"errors"
	"fmt"
	"os"

	"github.com/STAIxBWLB/dotfiles/internal/fileutil"
)

type templatedFile struct {
	templatePath string
	destPath     string
	isTemplate   bool
	perm         os.FileMode
	root         *os.Root // optional confinement shared by the module's check and write paths
	// postRender, when set, rewrites the rendered content before the
	// check/apply comparison — e.g. to preserve foreign keys in a file the
	// template otherwise owns wholesale.
	postRender func(rc *RunContext, rendered []byte) ([]byte, error)
	// owns, when set, decides whether an existing file may be replaced. A file
	// it rejects belongs to the user and is only reported.
	owns func(old, content []byte) bool
}

func checkTemplatedFiles(rc *RunContext, files []templatedFile) ([]Change, error) {
	var changes []Change
	data := rc.Config.TemplateData(rc.HomeDir)

	for _, f := range files {
		content, err := renderTemplatedFile(rc, f, data)
		if err != nil {
			return nil, err
		}
		var needed bool
		if f.root != nil {
			old, err := fileutil.ReadHomeFile(f.root, f.destPath)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
			needed = err != nil || (!bytes.Equal(old, content) && (f.owns == nil || f.owns(old, content)))
		} else {
			needed = fileutil.NeedsUpdate(rc.Runner, f.destPath, content)
		}
		if needed {
			changes = append(changes, f.writeChange())
		}
	}

	return changes, nil
}

func applyTemplatedFiles(rc *RunContext, files []templatedFile) ([]string, error) {
	var messages []string
	data := rc.Config.TemplateData(rc.HomeDir)

	for _, f := range files {
		content, err := renderTemplatedFile(rc, f, data)
		if err != nil {
			return nil, err
		}
		var write fileutil.HomeWrite
		if f.root != nil {
			write, err = fileutil.EnsureHomeFile(rc.Runner, f.root, f.destPath, content, f.mode(), f.owns)
		} else {
			write.Changed, err = fileutil.EnsureFile(rc.Runner, rc.HomeDir, f.destPath, content, f.mode())
		}
		if err != nil {
			return nil, fmt.Errorf("writing %s: %w", f.destPath, err)
		}
		switch {
		case write.Left:
			messages = append(messages, fmt.Sprintf("%s was not written by dot; left it alone (move it aside to let dot manage it)", f.destPath))
		case write.Changed:
			// The copy is named only when one was really taken.
			message := fmt.Sprintf("wrote %s", f.destPath)
			if write.BackupPath != "" {
				message += fmt.Sprintf(" (backup: %s)", write.BackupPath)
			}
			messages = append(messages, message)
		}
	}

	return messages, nil
}

func renderTemplatedFile(rc *RunContext, f templatedFile, data map[string]any) ([]byte, error) {
	var content []byte
	var err error
	if f.isTemplate {
		content, err = rc.Template.Render(f.templatePath, data)
		if err != nil {
			return nil, fmt.Errorf("rendering %s: %w", f.templatePath, err)
		}
	} else {
		content, err = rc.Template.ReadStatic(f.templatePath)
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", f.templatePath, err)
		}
	}
	if f.postRender != nil {
		content, err = f.postRender(rc, content)
		if err != nil {
			return nil, fmt.Errorf("post-processing %s: %w", f.templatePath, err)
		}
	}
	return content, nil
}

func (f templatedFile) writeChange() Change {
	return Change{
		Description: fmt.Sprintf("write %s", f.destPath),
		Command:     fmt.Sprintf("%s %s -> %s", f.action(), f.templatePath, f.destPath),
	}
}

func (f templatedFile) action() string {
	if f.isTemplate {
		return "render"
	}
	return "copy"
}

func (f templatedFile) mode() os.FileMode {
	if f.perm == 0 {
		return 0644
	}
	return f.perm
}
