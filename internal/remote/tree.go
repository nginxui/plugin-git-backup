package remote

import (
	"errors"
	"slices"
	"sort"
	"strings"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"

	"github.com/nginxui/plugin-git-backup/internal/settings"
)

// The files are written as git objects without a working tree, so nothing of
// the repository is ever checked out and odd names or line endings of the
// platform do not matter.

// maxDepth bounds the walk of the folder. Nginx UI lists files up to eight
// directories deep.
const maxDepth = 12

func isExecutable(mode filemode.FileMode) bool { return mode == filemode.Executable }

// put stores a tree or a commit.
func (s *store) put(o interface {
	Encode(plumbing.EncodedObject) error
}) (plumbing.Hash, error) {
	encoded := s.NewEncodedObject()
	if err := o.Encode(encoded); err != nil {
		return plumbing.ZeroHash, err
	}
	return s.SetEncodedObject(encoded)
}

// putBlob stores a file.
func (s *store) putBlob(content []byte) (plumbing.Hash, error) {
	encoded := s.NewEncodedObject()
	encoded.SetType(plumbing.BlobObject)
	encoded.SetSize(int64(len(content)))
	w, err := encoded.Writer()
	if err != nil {
		return plumbing.ZeroHash, err
	}
	if _, err := w.Write(content); err != nil {
		return plumbing.ZeroHash, err
	}
	if err := w.Close(); err != nil {
		return plumbing.ZeroHash, err
	}
	return s.SetEncodedObject(encoded)
}

// hashSnapshot reads the files one after the other and stores those the
// folder does not have yet.
func (s *store) hashSnapshot(snapshot Snapshot, base plumbing.Hash, folder string) (wanted, error) {
	want := wanted{files: map[string]plumbing.Hash{}, keep: map[string]bool{}}
	var root plumbing.Hash
	if !base.IsZero() {
		commit, err := object.GetCommit(s, base)
		if err != nil {
			return want, err
		}
		root = commit.TreeHash
	}
	have, err := s.folderFiles(root, folder)
	if err != nil {
		return want, err
	}

	for _, path := range snapshot.Files {
		content, err := snapshot.Read(path)
		switch {
		case errors.Is(err, ErrKeep):
			want.keep[path] = true
			continue
		case errors.Is(err, ErrGone):
			continue
		case err != nil:
			return want, readError{err}
		}
		hash := plumbing.ComputeHash(plumbing.BlobObject, content)
		if have[path].Hash != hash {
			if hash, err = s.putBlob(content); err != nil {
				return want, err
			}
		}
		want.files[path] = hash
	}
	return want, nil
}

// folderFiles lists every file below folder, relative to it.
func (s *store) folderFiles(root plumbing.Hash, folder string) (map[string]object.TreeEntry, error) {
	files := map[string]object.TreeEntry{}
	if root.IsZero() {
		return files, nil
	}
	tree := root
	if folder != "" {
		for part := range strings.SplitSeq(folder, "/") {
			entries, err := s.entries(tree)
			if err != nil {
				return nil, err
			}
			at := slices.IndexFunc(entries, func(e object.TreeEntry) bool { return e.Name == part })
			if at < 0 {
				return files, nil
			}
			if entries[at].Mode != filemode.Dir {
				return nil, permanent(settings.KeyFolder, "%q is a file in the repository, choose another folder.", part)
			}
			tree = entries[at].Hash
		}
	}

	var walk func(tree plumbing.Hash, prefix string, depth int) error
	walk = func(tree plumbing.Hash, prefix string, depth int) error {
		entries, err := s.entries(tree)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if entry.Mode != filemode.Dir {
				files[prefix+entry.Name] = entry
			} else if depth < maxDepth {
				if err := walk(entry.Hash, prefix+entry.Name+"/", depth+1); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return files, walk(tree, "", 1)
}

func (s *store) entries(tree plumbing.Hash) ([]object.TreeEntry, error) {
	if tree.IsZero() {
		return nil, nil
	}
	t, err := object.GetTree(s, tree)
	if err != nil {
		return nil, err
	}
	return t.Entries, nil
}

// edit returns a copy of a tree with files set or, for the zero hash,
// deleted. Entries no edit names stay as they are. A tree without entries is
// the zero hash, since git keeps no empty directories.
func (s *store) edit(tree plumbing.Hash, edits map[string]plumbing.Hash) (plumbing.Hash, error) {
	entries, err := s.entries(tree)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	byName := make(map[string]object.TreeEntry, len(entries))
	for _, entry := range entries {
		byName[entry.Name] = entry
	}

	nested := map[string]map[string]plumbing.Hash{}
	for path, hash := range edits {
		name, rest, inside := strings.Cut(path, "/")
		switch {
		case inside:
			if nested[name] == nil {
				nested[name] = map[string]plumbing.Hash{}
			}
			nested[name][rest] = hash
		case hash.IsZero():
			delete(byName, name)
		default:
			byName[name] = object.TreeEntry{Name: name, Mode: filemode.Regular, Hash: hash}
		}
	}
	for name, edits := range nested {
		var sub plumbing.Hash
		// A file that is now a directory gives way to it.
		if entry, ok := byName[name]; ok && entry.Mode == filemode.Dir {
			sub = entry.Hash
		}
		if sub, err = s.edit(sub, edits); err != nil {
			return plumbing.ZeroHash, err
		}
		if !sub.IsZero() {
			byName[name] = object.TreeEntry{Name: name, Mode: filemode.Dir, Hash: sub}
		} else if entry, ok := byName[name]; ok && entry.Mode == filemode.Dir {
			delete(byName, name)
		}
	}

	if len(byName) == 0 {
		return plumbing.ZeroHash, nil
	}
	result := &object.Tree{Entries: make([]object.TreeEntry, 0, len(byName))}
	for _, entry := range byName {
		result.Entries = append(result.Entries, entry)
	}
	sort.Sort(object.TreeEntrySorter(result.Entries))
	return s.put(result)
}
