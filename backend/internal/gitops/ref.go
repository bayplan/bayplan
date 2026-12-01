package gitops

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/transport"
)

// What a source follows. A branch moves with every push; a tag or a commit
// pins the content, so every sync applies the same thing (reproducible
// deploys, and rolling back is pointing at the previous tag).
const (
	RefBranch = "branch"
	RefTag    = "tag"
	RefCommit = "commit"
)

// commitRe: a full hash (SHA-1 or SHA-256). A short one could become
// ambiguous as the repository grows, and a pin must never change meaning.
var commitRe = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

// ValidateRef checks the ref for its type; "" if valid, else the reason.
// Pure.
func ValidateRef(refType, ref string) string {
	switch refType {
	case RefBranch:
		if plumbing.NewBranchReferenceName(ref).Validate() != nil {
			return "invalid branch name"
		}
	case RefTag:
		if plumbing.NewTagReferenceName(ref).Validate() != nil {
			return "invalid tag name"
		}
	case RefCommit:
		if !commitRe.MatchString(ref) {
			return "a pinned commit must be its full hash (40 or 64 lowercase hex characters)"
		}
	default:
		return "refType must be branch, tag or commit"
	}
	return ""
}

// FullRef is the ref a push webhook names for this source ("" for a commit:
// no push changes what a pinned commit contains). Pure.
func FullRef(refType, ref string) string {
	switch refType {
	case RefBranch:
		return plumbing.NewBranchReferenceName(ref).String()
	case RefTag:
		return plumbing.NewTagReferenceName(ref).String()
	}
	return ""
}

// checkout puts the source's ref in dir with the least history possible and
// returns the commit it resolves to.
func checkout(ctx context.Context, dir, url, refType, ref string, auth transport.AuthMethod) (string, error) {
	if refType == RefCommit {
		return checkoutCommit(ctx, dir, url, ref, auth)
	}
	name := plumbing.NewBranchReferenceName(ref)
	if refType == RefTag {
		name = plumbing.NewTagReferenceName(ref)
	}
	repo, err := git.PlainCloneContext(ctx, dir, false, &git.CloneOptions{URL: url, Auth: auth, Depth: 1, SingleBranch: true, ReferenceName: name, Tags: git.NoTags})
	if err != nil {
		return "", fmt.Errorf("failed to clone %s (%s %s): %w", url, refType, ref, err)
	}
	// An annotated tag points at a tag object: what is applied is its commit.
	h, err := repo.ResolveRevision(plumbing.Revision("HEAD^{commit}"))
	if err != nil {
		return "", fmt.Errorf("failed to read HEAD: %w", err)
	}
	return h.String(), nil
}

// checkoutCommit fetches just that commit (servers that allow fetching a
// reachable hash: GitHub, GitLab, Gitea, Bitbucket) and falls back to a full
// clone for the ones that do not.
func checkoutCommit(ctx context.Context, dir, url, hash string, auth transport.AuthMethod) (string, error) {
	repo, err := git.PlainInit(dir, false)
	if err != nil {
		return "", err
	}
	if _, err := repo.CreateRemote(&config.RemoteConfig{Name: "origin", URLs: []string{url}}); err != nil {
		return "", err
	}
	ferr := repo.FetchContext(ctx, &git.FetchOptions{RemoteName: "origin", Auth: auth, Depth: 1, Tags: git.NoTags,
		RefSpecs: []config.RefSpec{config.RefSpec(hash + ":refs/heads/bayplan-pinned")}})
	if ferr != nil && !errors.Is(ferr, git.NoErrAlreadyUpToDate) {
		if ctx.Err() != nil || errors.Is(ferr, transport.ErrAuthenticationRequired) || errors.Is(ferr, transport.ErrAuthorizationFailed) || errors.Is(ferr, transport.ErrRepositoryNotFound) {
			return "", fmt.Errorf("failed to fetch %s (commit %s): %w", url, hash, ferr)
		}
		if err := os.RemoveAll(dir); err != nil {
			return "", err
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", err
		}
		if repo, err = git.PlainCloneContext(ctx, dir, false, &git.CloneOptions{URL: url, Auth: auth, NoCheckout: true, Tags: git.NoTags}); err != nil {
			return "", fmt.Errorf("failed to clone %s: %w", url, err)
		}
	}
	w, err := repo.Worktree()
	if err != nil {
		return "", err
	}
	if err := w.Checkout(&git.CheckoutOptions{Hash: plumbing.NewHash(hash), Force: true}); err != nil {
		if strings.Contains(err.Error(), "not found") {
			return "", fmt.Errorf("commit %s is not in %s", hash, url)
		}
		return "", fmt.Errorf("failed to check out commit %s: %w", hash, err)
	}
	return hash, nil
}
