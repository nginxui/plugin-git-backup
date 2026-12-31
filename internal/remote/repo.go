package remote

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/go-git/go-billy/v5/osfs"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/plumbing/transport/client"
	"github.com/go-git/go-git/v5/storage/filesystem"

	"github.com/nginxui/plugin-git-backup/internal/settings"
)

const (
	remoteName = "origin"
	// maxPackBytes bounds what one fetch may download.
	maxPackBytes = 256 << 20
	// maxAttempts is how often a push that lost a race is replayed.
	maxAttempts = 5
	// maxPacks and maxLooseObjects renew the clone before it grows: every push
	// leaves loose objects and every foreign commit a pack.
	maxPacks        = 50
	maxLooseObjects = 5000
	objectCache     = 4 * cache.MiByte
	largeObject     = 1 << 20
)

// Op is what happened to a file.
type Op string

// The changes a commit can hold.
const (
	Added    Op = "add"
	Modified Op = "update"
	Deleted  Op = "delete"
)

// Change is one changed file, relative to the folder.
type Change struct {
	Path string
	Op   Op
}

// Snapshot is the state the folder should have.
type Snapshot struct {
	// Files are the paths to back up, relative to the folder.
	Files []string
	// Incomplete says that Files may miss some files, so nothing is deleted.
	Incomplete bool
	// Read returns the content of one of Files, ErrKeep or ErrGone. Any other
	// error ends the backup.
	Read func(path string) ([]byte, error)
	// Owns reports whether a path in the folder belongs to the backup. A file
	// it does not own is never deleted.
	Owns func(path string) bool
}

var (
	// ErrKeep says that the content of a file cannot be backed up. Its last
	// backed up version stays as it is.
	ErrKeep = errors.New("keep the last version")
	// ErrGone says that a file does not exist any more.
	ErrGone = errors.New("the file is gone")
)

// Job is one backup.
type Job struct {
	Settings settings.Settings
	Snapshot Snapshot
	// Message writes the commit message.
	Message func([]Change) string
	Time    time.Time
}

// Result says what a backup did. Commit is empty when nothing changed.
type Result struct {
	Commit  string
	Changes []Change
}

// Repo is the local clone, a bare repository without history. Everything in
// it can be fetched again, so it is thrown away whenever it does not fit.
type Repo struct {
	dir string
}

// NewRepo keeps the clone in dir.
func NewRepo(dir string) *Repo { return &Repo{dir: dir} }

// Check connects with write access and reports what it found, without
// changing anything.
func Check(ctx context.Context, conn *Conn) (string, error) {
	s := conn.settings
	refs, err := advertised(ctx, conn)
	if err != nil {
		return "", explain(err, s)
	}
	switch {
	case len(refs) == 0:
		return fmt.Sprintf("Connected with write access. The repository is empty, the first backup creates the branch %s.", s.Branch), nil
	case refs[string(plumbing.NewBranchReferenceName(s.Branch))].IsZero():
		return fmt.Sprintf("Connected with write access. The first backup creates the branch %s.", s.Branch), nil
	}
	return fmt.Sprintf("Connected with write access. The branch %s exists.", s.Branch), nil
}

// advertised lists the references the server offers to someone who pushes.
func advertised(ctx context.Context, conn *Conn) (map[string]plumbing.Hash, error) {
	auth, err := conn.auth(ctx)
	if err != nil {
		return nil, err
	}
	endpoint, err := transport.NewEndpoint(conn.settings.URL)
	if err != nil {
		return nil, permanent(settings.KeyURL, "The repository URL is not a valid address.")
	}
	endpoint.CaBundle = conn.settings.CA
	endpoint.Proxy = conn.proxyOptions()
	return bounded(ctx, func() (map[string]plumbing.Hash, error) {
		c, err := client.NewClient(endpoint)
		if err != nil {
			return nil, err
		}
		session, err := c.NewReceivePackSession(endpoint, auth)
		if err != nil {
			return nil, err
		}
		defer session.Close()
		refs, err := session.AdvertisedReferencesContext(ctx)
		if errors.Is(err, transport.ErrEmptyRemoteRepository) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		return refs.References, nil
	})
}

// Backup brings the folder of the branch in line with the snapshot and
// pushes at most one commit. Commits of others are kept: when one arrives in
// between, the change is made again on top of it.
func (r *Repo) Backup(ctx context.Context, conn *Conn, job Job) (Result, error) {
	result, err := r.backup(ctx, conn, job)
	err = explain(err, job.Settings)
	if mayBeTheClone(err) && ctx.Err() == nil {
		if err = r.Reset(); err == nil {
			result, err = r.backup(ctx, conn, job)
			err = explain(err, job.Settings)
		}
	}
	if err != nil {
		conn.forget()
		return Result{}, err
	}
	return result, nil
}

// Reset removes the clone.
func (r *Repo) Reset() error { return os.RemoveAll(r.dir) }

func (r *Repo) backup(ctx context.Context, conn *Conn, job Job) (Result, error) {
	st, err := r.open(job.Settings.URL)
	if err != nil {
		return Result{}, localError{err}
	}
	defer st.Close()

	remote := git.NewRemote(st, &config.RemoteConfig{Name: remoteName, URLs: []string{job.Settings.URL}})
	base, err := fetch(ctx, remote, st, conn)
	if err != nil {
		return Result{}, err
	}
	want, err := st.hashSnapshot(job.Snapshot, base, job.Settings.Folder)
	if err != nil {
		return Result{}, localError{err}
	}

	for attempt := 1; ; attempt++ {
		commit, changes, err := st.commit(base, want, job)
		if err != nil {
			return Result{}, localError{err}
		}
		if len(changes) == 0 {
			return Result{}, nil
		}
		pushErr := push(ctx, remote, conn, commit, job.Settings.Branch)
		if pushErr == nil {
			return Result{Commit: commit.String(), Changes: changes}, nil
		}
		if ctx.Err() != nil {
			return Result{}, ctx.Err()
		}

		// Only the server knows whether the push lost against another one.
		head, err := fetch(ctx, remote, st, conn)
		switch {
		case err != nil:
			return Result{}, err
		case head == commit:
			// It arrived, only the answer got lost.
			return Result{Commit: commit.String(), Changes: changes}, nil
		case head == base:
			return Result{}, rejected(pushErr, job.Settings)
		case attempt == maxAttempts:
			return Result{}, temporary("The branch %s changes all the time, the push lost against other commits %d times.", job.Settings.Branch, attempt)
		}
		base = head
		if err := sleep(ctx, time.Duration(attempt)*200*time.Millisecond); err != nil {
			return Result{}, err
		}
	}
}

// rejected explains a push the server refused although nobody else pushed.
func rejected(err error, s settings.Settings) error {
	text := err.Error()
	// Missing objects are no refusal: the clone took them for known.
	if _, reason, ok := strings.Cut(text, "command error on "); ok && !strings.Contains(reason, "missing necessary objects") {
		return permanent(settings.KeyBranch, "The Git server refused the push to %s. Check the branch protection and the rights of the credentials.", clean(reason, s))
	}
	return err
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// fetch gets the newest commit of the branch, without its history. It returns
// the zero hash when the branch or the whole repository is still empty.
func fetch(ctx context.Context, remote *git.Remote, st *store, conn *Conn) (plumbing.Hash, error) {
	auth, err := conn.auth(ctx)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	s := conn.settings
	local := plumbing.NewRemoteReferenceName(remoteName, s.Branch)
	spec := config.RefSpec("+" + string(plumbing.NewBranchReferenceName(s.Branch)) + ":" + string(local))
	_, err = bounded(ctx, func() (struct{}, error) {
		return struct{}{}, remote.FetchContext(ctx, &git.FetchOptions{
			RemoteName:   remoteName,
			RefSpecs:     []config.RefSpec{spec},
			Depth:        1,
			Auth:         auth,
			Tags:         git.NoTags,
			CABundle:     s.CA,
			ProxyOptions: conn.proxyOptions(),
		})
	})
	switch {
	case err == nil, errors.Is(err, git.NoErrAlreadyUpToDate):
	case errors.Is(err, transport.ErrEmptyRemoteRepository), errors.Is(err, git.NoMatchingRefSpecError{}):
		return plumbing.ZeroHash, nil
	default:
		return plumbing.ZeroHash, err
	}
	ref, err := st.Reference(local)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	return ref.Hash(), nil
}

// push sends one commit. The refspec has no plus sign, so neither go-git nor
// the server ever drops a commit of someone else.
func push(ctx context.Context, remote *git.Remote, conn *Conn, commit plumbing.Hash, branch string) error {
	auth, err := conn.auth(ctx)
	if err != nil {
		return err
	}
	spec := config.RefSpec(commit.String() + ":" + string(plumbing.NewBranchReferenceName(branch)))
	_, err = bounded(ctx, func() (struct{}, error) {
		return struct{}{}, remote.PushContext(ctx, &git.PushOptions{
			RemoteName:   remoteName,
			RefSpecs:     []config.RefSpec{spec},
			Auth:         auth,
			CABundle:     conn.settings.CA,
			ProxyOptions: conn.proxyOptions(),
		})
	})
	if errors.Is(err, git.NoErrAlreadyUpToDate) {
		return nil
	}
	return err
}

// urlFile in the clone names the repository it belongs to. go-git takes the
// commits a shallow clone starts with for known to the server, so a clone must
// never be used with another one.
const urlFile = "nginx-ui-url"

// open returns the clone of url, a new one when there is none that fits.
func (r *Repo) open(url string) (*store, error) {
	if owner, err := os.ReadFile(filepath.Join(r.dir, urlFile)); err != nil || string(owner) != url || r.isWorn() {
		if err := r.Reset(); err != nil {
			return nil, err
		}
	}
	if err := os.MkdirAll(r.dir, 0o700); err != nil {
		return nil, err
	}
	st := &store{filesystem.NewStorageWithOptions(osfs.New(r.dir), cache.NewObjectLRU(objectCache), filesystem.Options{
		LargeObjectThreshold: largeObject,
	})}
	if err := st.Init(); err != nil {
		return nil, err
	}
	return st, os.WriteFile(filepath.Join(r.dir, urlFile), []byte(url), 0o600)
}

// isWorn reports whether the clone collected enough garbage to start over.
func (r *Repo) isWorn() bool {
	packs, _ := filepath.Glob(filepath.Join(r.dir, "objects", "pack", "*.pack"))
	loose, _ := filepath.Glob(filepath.Join(r.dir, "objects", "[0-9a-f][0-9a-f]", "*"))
	return len(packs) > maxPacks || len(loose) > maxLooseObjects
}

// store is the object storage of the clone.
type store struct {
	*filesystem.Storage
}

// errTooLarge stops a download at maxPackBytes.
var errTooLarge = errors.New("the repository is too large")

// PackfileWriter bounds the packs a server can make the plugin store.
func (s *store) PackfileWriter() (io.WriteCloser, error) {
	w, err := s.Storage.PackfileWriter()
	if err != nil {
		return nil, err
	}
	return &boundedWriter{WriteCloser: w, left: maxPackBytes}, nil
}

type boundedWriter struct {
	io.WriteCloser
	left int64
}

func (w *boundedWriter) Write(p []byte) (int, error) {
	if w.left -= int64(len(p)); w.left < 0 {
		return 0, errTooLarge
	}
	return w.WriteCloser.Write(p)
}

// commit makes the folder of base equal to want. It writes nothing when that
// is the case already.
func (s *store) commit(base plumbing.Hash, want wanted, job Job) (plumbing.Hash, []Change, error) {
	var root plumbing.Hash
	var parents []plumbing.Hash
	if !base.IsZero() {
		commit, err := object.GetCommit(s, base)
		if err != nil {
			return plumbing.ZeroHash, nil, err
		}
		root = commit.TreeHash
		parents = []plumbing.Hash{base}
	}

	have, err := s.folderFiles(root, job.Settings.Folder)
	if err != nil {
		return plumbing.ZeroHash, nil, err
	}
	edits, changes := diff(have, want, job.Snapshot)
	if len(changes) == 0 {
		return plumbing.ZeroHash, nil, nil
	}
	prefixed := make(map[string]plumbing.Hash, len(edits))
	for path, hash := range edits {
		prefixed[join(job.Settings.Folder, path)] = hash
	}
	tree, err := s.edit(root, prefixed)
	if err != nil {
		return plumbing.ZeroHash, nil, err
	}
	if tree.IsZero() {
		// Every file of the repository went away, git has a tree for that too.
		if tree, err = s.put(&object.Tree{}); err != nil {
			return plumbing.ZeroHash, nil, err
		}
	}

	signature := object.Signature{Name: job.Settings.AuthorName, Email: job.Settings.AuthorEmail, When: job.Time}
	hash, err := s.put(&object.Commit{
		Author:       signature,
		Committer:    signature,
		Message:      job.Message(changes),
		TreeHash:     tree,
		ParentHashes: parents,
	})
	return hash, changes, err
}

// wanted is what the folder should hold: files by their hash, and paths that
// stay as they are.
type wanted struct {
	files map[string]plumbing.Hash
	keep  map[string]bool
}

// diff compares the folder with the wanted files. A zero hash in edits
// deletes the file.
func diff(have map[string]object.TreeEntry, want wanted, snapshot Snapshot) (map[string]plumbing.Hash, []Change) {
	edits := map[string]plumbing.Hash{}
	var changes []Change
	for path, hash := range want.files {
		entry, exists := have[path]
		switch {
		case !exists:
			changes = append(changes, Change{path, Added})
		case entry.Hash != hash || !entry.Mode.IsRegular() && !isExecutable(entry.Mode):
			changes = append(changes, Change{path, Modified})
		default:
			continue
		}
		edits[path] = hash
	}
	if !snapshot.Incomplete {
		for path := range have {
			if _, exists := want.files[path]; exists || want.keep[path] || !snapshot.Owns(path) {
				continue
			}
			changes = append(changes, Change{path, Deleted})
			edits[path] = plumbing.ZeroHash
		}
	}
	slices.SortFunc(changes, func(a, b Change) int { return strings.Compare(a.Path, b.Path) })
	return edits, changes
}

func join(folder, path string) string {
	if folder == "" {
		return path
	}
	return folder + "/" + path
}
