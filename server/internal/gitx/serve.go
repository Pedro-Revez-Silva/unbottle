package gitx

import (
	"bytes"
	"context"
	"io"
	"strings"
)

// UploadPack serves git-upload-pack (clone and fetch) over the stateless smart HTTP
// protocol. Only HEAD, branches and tags are advertised, and clients may only ask for
// objects reachable from those: requests for any other object ID are refused. Hiding the
// other refs keeps internal namespaces out of clones; it is not an access boundary
// between objects of the same repository.
func (m *Mirror) UploadPack(ctx context.Context, advertise bool, stdin io.Reader, stdout io.Writer) error {
	args := []string{
		"-c", "uploadpack.hideRefs=refs/",
		"-c", "uploadpack.hideRefs=!refs/heads/",
		"-c", "uploadpack.hideRefs=!refs/tags/",
		"-c", "uploadpack.allowTipSHA1InWant=false",
		"-c", "uploadpack.allowReachableSHA1InWant=false",
		"-c", "uploadpack.allowAnySHA1InWant=false",
		"-c", "uploadpack.allowRefInWant=false",
		"-c", "uploadpack.allowFilter=false",
		"upload-pack", "--stateless-rpc", "--strict", "--timeout=600",
	}
	if advertise {
		args = append(args, "--advertise-refs")
	}
	cmd := m.SafeCmd(ctx, nil, append(args, ".")...)
	var stderr bytes.Buffer
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, &stderr
	if err := cmd.Run(); err != nil {
		return &ErrGit{Args: []string{"upload-pack"}, Stderr: strings.TrimSpace(stderr.String()), Err: err}
	}
	return nil
}
