package registry

import (
	"context"
	"fmt"
	"net/http"
)

// Pinned checks that repo (no tag, no digest) still holds digest, by a HEAD of
// the manifest at that digest. It returns the digest the registry answers with.
func Pinned(ctx context.Context, repo, digest, user, pass string) (string, error) {
	host, repoPath, _, ok := ParseRef(repo)
	if !ok {
		return "", fmt.Errorf("%w: %q", ErrBadRef, repo)
	}
	resp, err := do(ctx, http.MethodHead, "https://"+host+"/v2/"+repoPath+"/manifests/"+digest, repoPath, user, pass)
	if err != nil {
		return "", err
	}
	_ = resp.Body.Close() // HEAD: headers are the payload
	dg := resp.Header.Get("Docker-Content-Digest")
	if dg == "" {
		return "", fmt.Errorf("registry %s: no digest header for %s", host, repoPath)
	}
	return dg, nil
}
