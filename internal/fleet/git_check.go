/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package fleet

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	autoscalingv1alpha1 "github.com/sartorproj/sartor/api/v1alpha1"
	"github.com/sartorproj/sartor/internal/access"
	"github.com/sartorproj/sartor/internal/clusters"
	"github.com/sartorproj/sartor/internal/database"
	"github.com/sartorproj/sartor/internal/engine"
	"github.com/sartorproj/sartor/internal/gitops/provider"
	"github.com/sartorproj/sartor/internal/redact"
	"github.com/sartorproj/sartor/internal/secretref"
	"github.com/sartorproj/sartor/internal/service"
	"github.com/sartorproj/sartor/internal/store"
)

const (
	// repositoryProblemsLast is how long a repository counts as not usable after the last
	// try. Nobody may write to it anymore.
	repositoryProblemsLast = 7 * 24 * time.Hour
	// repositoryAskEvery is how often a server asks whether a repository is there.
	repositoryAskEvery = 10 * time.Minute
	// gitNoteEvery is how often a server saves the same again.
	gitNoteEvery = time.Minute

	// The reasons of repositories in git_checks.
	repositoryNotReadable = "notReadable"
	repositoryNotWritable = "notWritable"
)

// gitCheckOf has another name for other settings, so that a result only counts for those it
// is about.
func gitCheckOf(atelier *autoscalingv1alpha1.Atelier) string {
	settings, _ := json.Marshal(atelier.Spec.GitProvider)
	sum := sha256.Sum256(settings)
	return hex.EncodeToString(sum[:8])
}

// gitCheck is what is known about the connection to Git.
type gitCheck struct {
	at              time.Time // zero before the first check
	reason, message string
	secretVersion   string
	expires         *time.Time
	// repositories are those that can't be used, with the reason.
	repositories [][2]string
}

func (f *Fleet) gitCheck(ctx context.Context, name string) (c gitCheck, err error) {
	return c, f.DB.Query(ctx, func(rows pgx.Rows) error {
		var row gitCheck
		var repository string
		if err := rows.Scan(&repository, &row.at, &row.reason, &row.message, &row.secretVersion, &row.expires); err != nil {
			return err
		}
		if repository != "" {
			c.repositories = append(c.repositories, [2]string{repository, row.reason})
			return nil
		}
		row.repositories, c = c.repositories, row
		return nil
	}, `SELECT repository, checked_at, reason, message, secret_version, token_expires_at FROM git_checks
		WHERE settings = $1 AND (repository = '' OR checked_at > now() - $2::interval) ORDER BY repository`, name, repositoryProblemsLast)
}

// checkGit checks the connection to Git when it is time to. While the provider wants no
// requests, it isn't asked.
func (f *Fleet) checkGit(ctx context.Context) error {
	if !f.WriteToGit {
		return nil
	}
	atelier, err := f.Own.Atelier(ctx)
	if errors.Is(err, store.ErrNoAtelier) {
		return nil
	}
	if err != nil {
		return err
	}
	until, err := f.pauseOf(atelier).Until(ctx)
	if err != nil {
		return err
	}
	if f.Now().Before(until) {
		return nil
	}
	last, err := f.gitCheck(ctx, gitCheckOf(atelier))
	if err != nil {
		return err
	}
	version, _ := f.gitSecret(ctx, atelier)
	wait := clusters.CheckCentral
	if last.reason != "" {
		wait = clusters.CheckCentralAgain
	}
	expired := last.expires != nil && last.at.Before(*last.expires) && time.Now().After(*last.expires)
	if version == last.secretVersion && time.Since(last.at) < wait && !expired {
		return nil
	}
	limited, cancel := context.WithTimeout(ctx, checkEvery/2)
	defer cancel()
	return f.probeGit(limited, atelier)
}

// gitSecret returns the version of the Secret, and what must not be in a message.
func (f *Fleet) gitSecret(ctx context.Context, atelier *autoscalingv1alpha1.Atelier) (version string, values []string) {
	secret, err := secretref.Get(ctx, f.Kubernetes, f.Namespace, atelier.Spec.GitProvider.SecretRef)
	if err != nil {
		return "", nil // The check says why.
	}
	for _, key := range []string{"token", "privateKey"} {
		if v := strings.TrimSpace(string(secret.Data[key])); v != "" {
			values = append(values, v)
		}
	}
	return cmp.Or(secret.ResourceVersion, "unknown"), values
}

// probeGit asks the provider now, and keeps the result.
func (f *Fleet) probeGit(ctx context.Context, atelier *autoscalingv1alpha1.Atelier) error {
	pause := f.pauseOf(atelier)
	version, secrets := f.gitSecret(ctx, atelier)
	asking, cancel := context.WithTimeout(ctx, sourceTimeout)
	defer cancel()
	var connection provider.Connection
	p, err := engine.NewGitProvider(asking, f.Kubernetes, atelier, f.Namespace, f.NewGitProvider)
	reason := ""
	switch {
	case secretref.IsNamespaceError(err):
		reason = engine.ReasonSecretNamespaceNotAllowed
	case err != nil:
		reason = engine.ReasonConnectionFailed
	default:
		if connection, err = provider.Probe(asking, p); err != nil {
			reason = cmp.Or(gitProblem(err), engine.ReasonConnectionFailed)
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if provider.RateLimited(err) {
		if _, ok := f.pausedUntil(ctx, nil, pause, err); !ok {
			_, _ = f.pausedUntil(ctx, nil, pause, &provider.RateLimitError{Err: errors.New("the provider wants fewer requests")})
		}
		return nil // It says nothing about the credentials.
	}
	if at := connection.RateLimitedUntil; at != nil {
		_, _ = f.pausedUntil(ctx, nil, pause, &provider.RateLimitError{ResetAt: *at, Err: errors.New("no requests are left")})
	}
	message := ""
	if err != nil {
		message = gitMessage(reason)
		if reason != engine.ReasonTokenRefused {
			message = asText(redact.Text(redact.Tokens(err.Error(), secrets...)))
		}
	}
	return f.DB.InTx(ctx, func(tx pgx.Tx) error {
		// Other credentials can have other rights.
		if _, err := tx.Exec(ctx, `DELETE FROM git_checks WHERE settings <> $1 OR repository <> '' AND (checked_at < now() - $3::interval
			OR EXISTS (SELECT FROM git_checks c WHERE c.settings = $1 AND c.repository = '' AND c.secret_version NOT IN ('', $2)))`,
			pause.check, version, repositoryProblemsLast); err != nil {
			return err
		}
		// A token that is refused doesn't say anymore when it expired.
		_, err := tx.Exec(ctx, `INSERT INTO git_checks AS old (settings, repository, reason, message, secret_version, token_expires_at) VALUES ($1, '', $2, $3, $4, $5)
			ON CONFLICT (settings, repository) DO UPDATE SET checked_at = now(), reason = $2, message = $3, secret_version = $4,
				token_expires_at = CASE WHEN $2 <> '' AND old.secret_version = $4 THEN coalesce($5, old.token_expires_at) ELSE $5 END`,
			pause.check, reason, message, version, connection.TokenExpiresAt)
		return err
	})
}

// gitProblem returns the reason for err, an answer of the provider or none, if it is about
// the connection as a whole and has a name.
func gitProblem(err error) string {
	switch status := provider.Status(err); {
	case err == nil, provider.RateLimited(err):
		return ""
	case errors.Is(err, provider.ErrTokenRefused), status == http.StatusUnauthorized:
		return engine.ReasonTokenRefused
	case errors.Is(err, provider.ErrTokenNotAllowed), status == http.StatusForbidden:
		return engine.ReasonTokenNotAllowed
	case status >= http.StatusInternalServerError, status == 0 && provider.Unavailable(err):
		return engine.ReasonUnreachable
	}
	return ""
}

// gitMessage is for what a pull request ran into. Its error can name a repository, which not
// everybody may see.
func gitMessage(reason string) string {
	switch reason {
	case engine.ReasonTokenRefused:
		return "The Git provider refuses the credentials: they are invalid, expired or revoked. Replace them in the Secret"
	case engine.ReasonUnreachable:
		return "The Git provider can't be reached or has a problem"
	}
	return ""
}

// GitConnection tells whether pull requests can be opened, and what is in their way. Only who
// sees everything is told about repositories. No controller has to run for that, so it isn't
// what the status of the Atelier says.
func (f *Fleet) GitConnection(ctx context.Context, atelier *autoscalingv1alpha1.Atelier, scope access.Scope) (out service.GitConnection, err error) {
	if !f.WriteToGit {
		return service.GitConnection{
			Reason: engine.ReasonWriteBackDisabled, Message: "This server opens no pull requests, so the connection isn't checked",
		}, nil
	}
	pause := f.pauseOf(atelier)
	c, err := f.gitCheck(ctx, pause.check)
	var until time.Time
	if err == nil {
		until, err = pause.Until(ctx)
	}
	if errors.Is(err, database.ErrUnavailable) {
		return service.GitConnection{}, nil // nobody knows
	}
	if err != nil {
		return out, err
	}
	if !c.at.IsZero() {
		connected, at := c.reason == "", c.at.UTC()
		out.Connected, out.CheckedAt = &connected, &at
	}
	switch {
	case c.reason == engine.ReasonTokenRefused && c.expires != nil && !c.expires.After(c.at):
		out.Reason = engine.ReasonTokenExpired
		out.Message = fmt.Sprintf("The Git token expired on %s. Replace it in the Secret", c.expires.UTC().Format(time.DateOnly))
	case c.reason != "":
		out.Reason, out.Message = c.reason, c.message
	case f.Now().Before(until):
		out.Reason = engine.ReasonRateLimited
		out.Message = fmt.Sprintf("The rate limit of the Git provider is reached. Pull requests go on by themselves after %s", until.UTC().Format(time.RFC3339))
	case scope.All() && len(c.repositories) > 0:
		out.Reason, out.Message = engine.ReasonRepositoryNotAllowed, repositoriesMessage(c.repositories)
	case c.expires != nil && c.expires.Before(time.Now().Add(engine.TokenExpiryNotice)):
		out.Reason = engine.ReasonTokenExpiresSoon
		out.Message = fmt.Sprintf("The Git token expires on %s. Replace it in the Secret before then", c.expires.UTC().Format(time.DateOnly))
	}
	return out, nil
}

func repositoriesMessage(repositories [][2]string) string {
	const limit = 5
	var parts []string
	for _, kind := range [][2]string{
		{repositoryNotReadable, "The credentials can't read %s, or it doesn't exist"},
		{repositoryNotWritable, "The credentials may not write to %s"},
	} {
		var names []string
		for _, r := range repositories {
			if r[1] == kind[0] {
				names = append(names, r[0])
			}
		}
		if more := len(names) - limit; more > 0 {
			names = append(names[:limit], fmt.Sprintf("%d more", more))
		}
		if len(names) > 0 {
			parts = append(parts, fmt.Sprintf(kind[1], strings.Join(names, ", ")))
		}
	}
	return strings.Join(parts, ". ")
}

// gitNotes keeps a server from saving the same with every request.
type gitNotes struct {
	mu   sync.Mutex
	last map[string]gitNote
}

type gitNote struct {
	what string
	at   time.Time
}

// again tells whether what has to be said about key: it is new, or the last time is long ago.
func (n *gitNotes) again(key, what string, every time.Duration) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if last := n.last[key]; last.what == what && time.Since(last.at) < every {
		return false
	}
	if n.last == nil {
		n.last = map[string]gitNote{}
	}
	n.last[key] = gitNote{what, time.Now()}
	return true
}

func (n *gitNotes) forget(key string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	delete(n.last, key)
}

// watchedGit returns what creates providers that tell what became of real requests. check
// returns the name of the settings they are for.
func (f *Fleet) watchedGit(check func() string) engine.GitProviderFactory {
	return func(cfg provider.Config) (provider.Provider, error) {
		create := f.NewGitProvider
		if create == nil {
			create = engine.DefaultGitProviderFactory
		}
		p, err := create(cfg)
		if err != nil || p == nil {
			return p, err
		}
		return &watchedProvider{Provider: p, fleet: f, check: check()}, nil
	}
}

// watchedProvider is a provider.Provider that tells the others what became of its requests.
type watchedProvider struct {
	provider.Provider
	fleet *Fleet
	check string
}

type gitRequest int

const (
	gitRead gitRequest = iota
	// gitWrite needs the right to write, and nothing but the repository has to be there.
	gitWrite
	// gitChange also needs what is changed.
	gitChange
)

// note saves what err says about the connection and the repository.
func (p *watchedProvider) note(ctx context.Context, repository string, kind gitRequest, err error) {
	if ctx.Err() != nil || provider.RateLimited(err) {
		return // It says nothing about either.
	}
	status := provider.Status(err)
	reason := gitProblem(err)
	if reason == engine.ReasonTokenNotAllowed {
		reason = "" // It is about the repository.
	}
	missing := errors.Is(err, provider.ErrNotFound)
	if err != nil && reason == "" && status == 0 && !missing {
		return
	}
	p.save(ctx, "", reason, kind)
	if reason != "" {
		return
	}
	switch {
	case err == nil:
		p.save(ctx, repository, "", kind)
	case status == http.StatusForbidden && kind == gitRead:
		p.save(ctx, repository, repositoryNotReadable, kind)
	case status == http.StatusForbidden:
		p.save(ctx, repository, repositoryNotWritable, kind)
	case missing || status == http.StatusNotFound:
		// Providers also say that about what the credentials may not see.
		readable, known := p.readable(ctx, repository)
		switch {
		case known && !readable:
			p.save(ctx, repository, repositoryNotReadable, kind)
		case known && kind == gitWrite && !missing:
			p.save(ctx, repository, repositoryNotWritable, kind)
		case known:
			p.save(ctx, repository, "", gitRead)
		}
	}
}

// readable asks whether the repository is there, but not again and again.
func (p *watchedProvider) readable(ctx context.Context, repository string) (readable, known bool) {
	reader, ok := p.Provider.(provider.RepositoryReader)
	if !ok || !p.fleet.gitNotes.again("ask "+p.check+" "+repository, "", repositoryAskEvery) {
		return false, false
	}
	err := reader.ReadRepository(ctx, repository)
	switch status := provider.Status(err); {
	case err == nil:
		return true, true
	case errors.Is(err, provider.ErrNotFound), status == http.StatusForbidden && !provider.RateLimited(err):
		return false, true
	}
	return false, false
}

// save keeps the result for a repository, or for the connection if it is empty. reason is
// empty when it works.
func (p *watchedProvider) save(ctx context.Context, repository, reason string, kind gitRequest) {
	notes, key := &p.fleet.gitNotes, p.check+" "+repository
	if repository != "" && kind != gitRead && reason == "" {
		key += " write"
	}
	if !notes.again(key, reason, gitNoteEvery) {
		return
	}
	var err error
	switch {
	case repository == "":
		// Reading works with a token that can't open pull requests.
		_, err = p.fleet.DB.Exec(ctx, `INSERT INTO git_checks AS old (settings, repository, reason, message) VALUES ($1, '', $2, $3)
			ON CONFLICT (settings, repository) DO UPDATE SET checked_at = now(), reason = $2, message = $3
			WHERE $4 OR $2 <> '' OR old.reason <> $5`,
			p.check, reason, gitMessage(reason), kind != gitRead, engine.ReasonTokenNotAllowed)
	case reason != "":
		_, err = p.fleet.DB.Exec(ctx, `INSERT INTO git_checks (settings, repository, reason) VALUES ($1, $2, $3)
			ON CONFLICT (settings, repository) DO UPDATE SET checked_at = now(), reason = $3`, p.check, repository, reason)
	default:
		_, err = p.fleet.DB.Exec(ctx, "DELETE FROM git_checks WHERE settings = $1 AND repository = $2 AND ($3 OR reason = $4)",
			p.check, repository, kind != gitRead, repositoryNotReadable)
	}
	if err != nil {
		notes.forget(key)
		p.fleet.Log.V(1).Info("Could not save what a request to Git said about the connection", "error", err.Error())
	}
}

// IsFormerURL is for provider.SamePullRequest.
func (p *watchedProvider) IsFormerURL(ctx context.Context, url string, pr *provider.PullRequest) (bool, error) {
	return provider.SamePullRequest(ctx, p.Provider, url, pr)
}

func (p *watchedProvider) GetFileContent(ctx context.Context, repository, path, ref string) ([]byte, error) {
	out, err := p.Provider.GetFileContent(ctx, repository, path, ref)
	p.note(ctx, repository, gitRead, err)
	return out, err
}

func (p *watchedProvider) CreateBranch(ctx context.Context, repository, branchName, baseBranch string) error {
	err := p.Provider.CreateBranch(ctx, repository, branchName, baseBranch)
	p.note(ctx, repository, gitWrite, err)
	return err
}

func (p *watchedProvider) GetBranchSHA(ctx context.Context, repository, branchName string) (string, error) {
	out, err := p.Provider.GetBranchSHA(ctx, repository, branchName)
	p.note(ctx, repository, gitRead, err)
	return out, err
}

func (p *watchedProvider) Commit(ctx context.Context, req provider.CommitRequest) (string, error) {
	out, err := p.Provider.Commit(ctx, req)
	kind := gitChange
	if req.StartSHA != "" {
		kind = gitWrite
	}
	p.note(ctx, req.Repository, kind, err)
	return out, err
}

func (p *watchedProvider) CreatePullRequest(ctx context.Context, req provider.CreatePRRequest) (*provider.PullRequest, error) {
	out, err := p.Provider.CreatePullRequest(ctx, req)
	p.note(ctx, req.Repository, gitWrite, err)
	return out, err
}

func (p *watchedProvider) UpdatePullRequest(ctx context.Context, repository string, number int, title, body string) (*provider.PullRequest, error) {
	out, err := p.Provider.UpdatePullRequest(ctx, repository, number, title, body)
	p.note(ctx, repository, gitChange, err)
	return out, err
}

func (p *watchedProvider) ClosePullRequest(ctx context.Context, repository string, number int, comment string) (*provider.PullRequest, error) {
	out, err := p.Provider.ClosePullRequest(ctx, repository, number, comment)
	p.note(ctx, repository, gitChange, err)
	return out, err
}

func (p *watchedProvider) FindOpenPullRequest(ctx context.Context, repository, headBranch, baseBranch string) (*provider.PullRequest, error) {
	out, err := p.Provider.FindOpenPullRequest(ctx, repository, headBranch, baseBranch)
	p.note(ctx, repository, gitRead, err)
	return out, err
}

func (p *watchedProvider) GetPullRequest(ctx context.Context, repository string, number int) (*provider.PullRequest, error) {
	out, err := p.Provider.GetPullRequest(ctx, repository, number)
	p.note(ctx, repository, gitRead, err)
	return out, err
}

func (p *watchedProvider) GetPullRequestByBranch(ctx context.Context, repository, headBranch string) (*provider.PullRequest, error) {
	out, err := p.Provider.GetPullRequestByBranch(ctx, repository, headBranch)
	p.note(ctx, repository, gitRead, err)
	return out, err
}
