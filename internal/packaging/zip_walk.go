package packaging

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// errLinkEscapes is the cause of a lambdaWalkStopError for a symlink whose
// target is outside the tree being zipped.
var errLinkEscapes = errors.New("symlink target is outside the zipped tree")

// walkReasonBrokenLink is the lambdaWalkStopError reason for a symlink that
// cannot be resolved.
const walkReasonBrokenLink = "it is a symlink whose target cannot be read"

// zipFileVisitor is called by walkZipTree for every file to zip. path is
// the file on disk (possibly through symlinks); rel is its path in the zip,
// relative to the walk root.
type zipFileVisitor func(path, rel string) error

// zipTreeWalker walks a tree for the Lambda zip. A zip holds real files, and
// symlinks in a Lambda package are not something to rely on, so a symlink is
// followed and its target's content is stored under the link's own path, as
// Node expects to find it. pnpm's node_modules (and Turbopack's hashed
// .next/node_modules externals) are links to directories, which
// filepath.Walk does not enter.
//
// Following links is bounded twice: a link must resolve inside bound (so a
// link to / or $HOME never puts files from outside the build into the zip),
// and a directory link back to one of its own ancestors is a cycle and is
// skipped.
type zipTreeWalker struct {
	bound     string
	visit     zipFileVisitor
	ancestors map[string]bool
}

// walkZipTree calls visit for every file under root, following symlinks
// that stay inside bound. root must itself be inside bound. An error is a
// *lambdaWalkStopError naming the path that stopped the walk, or visit's.
func walkZipTree(root, bound string, visit zipFileVisitor) error {
	realBound, err := filepath.EvalSymlinks(bound)
	if err != nil {
		return &lambdaWalkStopError{path: bound, reason: walkReasonUnreadable, cause: err}
	}

	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return &lambdaWalkStopError{path: root, reason: walkReasonUnreadable, cause: err}
	}

	walker := &zipTreeWalker{bound: realBound, visit: visit, ancestors: map[string]bool{}}

	return walker.walkDir(root, realRoot, "")
}

// walkDir walks dir, whose resolved path is realDir and whose path in the
// zip is rel. Entries come in lexical order, as with filepath.Walk.
func (w *zipTreeWalker) walkDir(dir, realDir, rel string) error {
	w.ancestors[realDir] = true
	defer delete(w.ancestors, realDir)

	entries, err := os.ReadDir(dir)
	if err != nil {
		return &lambdaWalkStopError{path: dir, reason: walkReasonUnreadable, cause: err}
	}

	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		entryRel := filepath.Join(rel, entry.Name())

		switch {
		case entry.Type()&fs.ModeSymlink != 0:
			err = w.walkLink(path, entryRel)
		case entry.IsDir():
			err = w.walkDir(path, filepath.Join(realDir, entry.Name()), entryRel)
		default:
			err = w.visit(path, entryRel)
		}

		if err != nil {
			return err
		}
	}

	return nil
}

// walkLink follows the symlink at path: a directory is walked under the
// link's path, a file is visited under it. A link that cannot be resolved or
// that resolves outside the bound stops the walk.
func (w *zipTreeWalker) walkLink(path, rel string) error {
	target, err := filepath.EvalSymlinks(path)
	if err != nil {
		return &lambdaWalkStopError{path: path, reason: walkReasonBrokenLink, cause: err}
	}

	if !pathInside(w.bound, target) {
		return &lambdaWalkStopError{
			path: path,
			reason: fmt.Sprintf("it is a symlink to %s, outside %s, and links that leave the build are "+
				"not followed so nothing outside it is zipped", target, w.bound),
			cause: errLinkEscapes,
		}
	}

	info, err := os.Stat(target)
	if err != nil {
		return &lambdaWalkStopError{path: path, reason: walkReasonBrokenLink, cause: err}
	}

	if !info.IsDir() {
		return w.visit(path, rel)
	}

	// A link to a directory it sits in would be walked forever.
	if w.ancestors[target] {
		return nil
	}

	return w.walkDir(path, target, rel)
}

// pathInside reports whether target is bound or below it. Both must be
// resolved (no symlinks) absolute paths.
func pathInside(bound, target string) bool {
	rel, err := filepath.Rel(bound, target)
	if err != nil {
		return false
	}

	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
