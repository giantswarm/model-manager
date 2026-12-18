package gitops

import "context"

// ErrGitHubConnectRequired asks for the caller's GitHub App authorization.
type ErrGitHubConnectRequired struct {
	URL string
}

func (e *ErrGitHubConnectRequired) Error() string {
	return "connect GitHub to model-manager to open a pull request as you, then call again"
}

func (e *ErrGitHubConnectRequired) Unwrap() error { return ErrAuthRequired }

type githubConnectAccepted struct{}

// WithGitHubConnectAccepted selects the direct grant on an accepted retry.
func WithGitHubConnectAccepted(ctx context.Context) context.Context {
	return context.WithValue(ctx, githubConnectAccepted{}, true)
}

// GitHubConnectAccepted reports that the caller accepted the connect URL.
func GitHubConnectAccepted(ctx context.Context) bool {
	accepted, _ := ctx.Value(githubConnectAccepted{}).(bool)
	return accepted
}
