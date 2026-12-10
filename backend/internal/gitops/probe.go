package gitops

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/transport"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	"github.com/go-git/go-git/v5/storage/memory"

	"github.com/bayplan/bayplan/internal/crypto"
)

// ProbeInput is a source as typed in the form, for Probe. SourceID, when not
// zero, is the saved source being edited: a blank Token or SSHKnownHosts then
// means "the stored one", with the same rules as Update.
type ProbeInput struct {
	SourceID                                                        int64
	RepoURL, RefType, Ref, Username, Token, AuthType, SSHKnownHosts string
}

// ErrStoredSecretElsewhere: the form leaves the credential blank but points at
// another repository. A test saves nothing, so reusing the stored secret there
// would hand it to whatever host was typed (the rule of Update).
var ErrStoredSecretElsewhere = errors.New("gitops: the stored credential is only reused against the saved repository; enter it again to test another one")

// ReusesStoredSecretElsewhere says whether a test of in against the saved
// source cur would send cur's stored credential to another repository: the
// form leaves it blank, the auth type is the same, and the repository is not.
func ReusesStoredSecretElsewhere(cur Source, in ProbeInput) bool {
	return in.Token == "" && cur.HasToken && cur.AuthType == in.AuthType && !sameRepo(cur.RepoURL, in.RepoURL)
}

// Probe checks that the repository is reachable with the credential and that
// the ref exists, like "git ls-remote": it lists the remote refs without
// cloning and applies nothing (a Sync would apply to the cluster). It returns
// the commit the ref points at; for a pinned commit, which ls-remote cannot
// confirm, only the access is checked and the hash is returned as given.
func (r *Reconciler) Probe(ctx context.Context, clusterID int64, in ProbeInput) (string, error) {
	if err := RejectLinkLocal(in.RepoURL); err != nil {
		return "", err
	}
	token, knownHosts := in.Token, strings.TrimSpace(in.SSHKnownHosts)
	if in.SourceID != 0 {
		cur, err := r.Get(ctx, in.SourceID)
		if err != nil {
			return "", err
		}
		if cur.ClusterID != clusterID {
			return "", ErrSourceNotFound
		}
		if token == "" && cur.HasToken && cur.AuthType == in.AuthType {
			if ReusesStoredSecretElsewhere(cur, in) {
				return "", ErrStoredSecretElsewhere
			}
			tok, err := r.keyring.Decrypt(crypto.KeyID(cur.keyID), cur.tokenEncrypted)
			if err != nil {
				return "", fmt.Errorf("failed to decrypt credential: %w", err)
			}
			token = string(tok)
		}
		if knownHosts == "" && in.AuthType == AuthSSH && cur.AuthType == AuthSSH && sameRepoHost(cur.RepoURL, in.RepoURL) {
			knownHosts = cur.sshKnownHosts
		}
	}

	// AppendPeeled adds "<tag>^{}" for annotated tags: the commit they point at,
	// which is what a sync checks out (the tag ref itself names the tag object).
	list := &git.ListOptions{PeelingOption: git.AppendPeeled}
	switch {
	case in.AuthType == AuthSSH:
		if token == "" {
			return "", errors.New("an SSH source needs a private key")
		}
		dir, err := os.MkdirTemp(r.workDir, "probe-")
		if err != nil {
			return "", fmt.Errorf("failed to create temporary directory: %w", err)
		}
		defer os.RemoveAll(dir)
		var auth transport.AuthMethod
		if auth, err = sshAuth(in.Username, token, knownHosts, dir); err != nil {
			return "", err
		}
		list.Auth = auth
	case token != "":
		user := in.Username
		if user == "" {
			user = "git" // GitHub/GitLab accept any username with a token
		}
		list.Auth = &githttp.BasicAuth{Username: user, Password: token}
	}

	pctx, cancel := context.WithTimeout(ctx, cloneTimeout)
	defer cancel()
	remote := git.NewRemote(memory.NewStorage(), &config.RemoteConfig{Name: "origin", URLs: []string{in.RepoURL}})
	refs, err := remote.ListContext(pctx, list)
	if err != nil {
		return "", fmt.Errorf("cannot list %s: %w", in.RepoURL, err)
	}
	if in.RefType == RefCommit {
		return in.Ref, nil
	}
	want := plumbing.ReferenceName(FullRef(in.RefType, in.Ref))
	found := ""
	for _, ref := range refs {
		switch ref.Name() {
		case want + "^{}":
			return ref.Hash().String(), nil
		case want:
			found = ref.Hash().String()
		}
	}
	if found != "" {
		return found, nil
	}
	if in.RefType == RefTag {
		return "", fmt.Errorf("the repository is reachable but has no tag %q", in.Ref)
	}
	return "", fmt.Errorf("the repository is reachable but has no branch %q", in.Ref)
}
