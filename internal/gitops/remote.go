package gitops

import (
	"errors"
	"net/http"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"github.com/giantswarm/gitops-commit/forge"
	"github.com/giantswarm/gitops-commit/forge/github"
)

// ErrRepositoryUnavailable is a commit whose repository the person's App user
// token does not reach: the App is not installed on it (or the repository
// does not exist, or the person cannot see it). The message names the
// repository and the App to install there.
var ErrRepositoryUnavailable = errors.New("repository unavailable")

// githubAPI is GitHub's REST API.
const githubAPI = "https://api.github.com"

// Remote is what a commit needs of GitHub, acting as the person: the pull
// request seams, the reads of the base and of its head commit (the plan reads
// at the head it resolves, and forge.Open cuts the branch there), and whether
// the person's token reaches a repository at all (GitHub's 404, alike for a
// repository the App is not installed on, one that does not exist and one the
// person cannot see, is false).
type Remote interface {
	forge.Remote
	forge.Reader
	forge.HeadReader
	forge.RepositoryAccess
}

// NewGitHub builds the remote of the person's App user token against the
// REST API at apiURL (https://api.github.com, or a GitHub Enterprise
// Server's …/api/v3).
func NewGitHub(token, apiURL string) (Remote, error) {
	opts := []github.Option{github.WithHTTPClient(&http.Client{
		Transport: otelhttp.NewTransport(nil),
		Timeout:   30 * time.Second,
	})}
	if apiURL != "" && apiURL != githubAPI {
		opts = append(opts, github.WithBaseURL(apiURL))
	}
	return github.New(token, opts...)
}
