package git

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"text/template"
	"unsafe"

	"github.com/go-git/go-billy/v5"
	"github.com/go-git/go-billy/v5/osfs"
	gogit "github.com/go-git/go-git/v5"
	gogitConfig "github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/plumbing/format/gitignore"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/storer"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/plumbing/transport/http"
	"github.com/go-git/go-git/v5/storage/filesystem"
	storagefsdotgit "github.com/go-git/go-git/v5/storage/filesystem/dotgit"
	giturl "github.com/kubescape/go-git-url"
	"github.com/spf13/viper"
	"github.com/tagoro9/fotingo/internal/config"
	"github.com/tagoro9/fotingo/internal/jira"
)

// Commit represents a git commit with its metadata
type Commit struct {
	Hash      string
	Message   string
	Author    string
	Additions int
	Deletions int
}

type Git interface {
	config.ConfigurableService
	// GetRemote returns the default git remote
	GetRemote() (giturl.IGitURL, error)
	// GetCurrentBranch returns the current branch name
	GetCurrentBranch() (string, error)
	// GetIssueId extracts the issue id from the current branch
	GetIssueId() (string, error)
	// CreateIssueBranch creates a new branch for the given issue
	CreateIssueBranch(issue *jira.Issue) (string, error)
	// CreateIssueWorktreeBranch creates a new linked worktree and issue branch.
	CreateIssueWorktreeBranch(issue *jira.Issue, options WorktreeOptions) (string, string, error)
	// Push pushes the current branch to the remote with upstream tracking
	Push() error
	// StashChanges stashes uncommitted changes with the provided message
	StashChanges(message string) error
	// PopStash pops the most recent stash
	PopStash() error
	// HasUncommittedChanges checks if there are uncommitted changes (staged or unstaged)
	HasUncommittedChanges() (bool, error)
	// HasStashableChanges checks whether tracked or staged changes require start's auto-stash flow.
	HasStashableChanges() (bool, error)
	// GetCommitsSince returns commits since the given reference
	GetCommitsSince(ref string) ([]Commit, error)
	// DoesBranchExistInRemote checks if a branch exists on the remote
	DoesBranchExistInRemote(branch string) (bool, error)
	// GetDefaultBranch returns the default branch (usually main or master)
	GetDefaultBranch() (string, error)
	// FetchDefaultBranch fetches the remote default branch and refreshes local tracking refs.
	FetchDefaultBranch() error
	// GetCommitsSinceDefaultBranch returns commits since the current branch diverged from the default branch
	GetCommitsSinceDefaultBranch() ([]Commit, error)
	// GetIssuesFromCommits extracts issue IDs from commit messages
	GetIssuesFromCommits(commits []Commit) []string
}

// WorktreeOptions controls where linked worktrees are created.
type WorktreeOptions struct {
	// ParentPath is the directory to create worktrees under. Relative paths are resolved from the active worktree root.
	ParentPath string
}

// WorktreeInfo describes a local git worktree.
type WorktreeInfo struct {
	Path   string
	Branch string
}

const issueWorktreeDirectoryPrefix = "fotingo-wt"

// CredentialProvider abstracts git credential retrieval for testability.
type CredentialProvider interface {
	GetCredentials(remoteURL string) (*http.BasicAuth, error)
}

// RemoteConfigurable allows reconfiguring a remote URL on a Git client.
// This is used in tests to point the remote to a local bare repo for operations
// while keeping the original URL for display purposes.
type RemoteConfigurable interface {
	ReconfigureRemoteURL(remoteName, newURL string)
}

// execCredentialProvider retrieves credentials using the git credential fill command.
type execCredentialProvider struct {
	dir string
}

type git struct {
	repo *gogit.Repository
	*config.ViperConfigurableService
	messages           *chan string
	credentialProvider CredentialProvider
}

var execGitCommand = func(dir string, env []string, args ...string) (string, string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = env

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	return strings.TrimSpace(stdout.String()), strings.TrimSpace(stderr.String()), err
}

// ReconfigureRemoteURL replaces all URLs for the named remote.
func (g *git) ReconfigureRemoteURL(remoteName, newURL string) {
	_ = g.repo.DeleteRemote(remoteName)
	_, _ = g.repo.CreateRemote(&gogitConfig.RemoteConfig{
		Name: remoteName,
		URLs: []string{newURL},
	})
}

func (g *git) GetRemote() (giturl.IGitURL, error) {
	remoteName := g.GetConfigString("remote")
	remote, remoteURL, err := g.getConfiguredRemote(remoteName)
	if err != nil {
		return nil, err
	}
	if remoteURL == "" {
		remoteURL = firstRemoteURL(remote)
	}
	gitUrl, err := giturl.NewGitURL(remoteURL)
	if err != nil {
		return nil, err
	}
	return gitUrl, nil
}

func (g *git) GetCurrentBranch() (string, error) {
	head, err := g.repo.Head()
	if err != nil {
		return "", normalizeRepositoryStateError(err)
	}
	if head.Name().IsBranch() {
		return head.Name().Short(), nil
	}
	return "", fmt.Errorf("HEAD is not pointing to a branch")
}

var IssueType = "ISSUE_TYPE"
var IssueKey = "ISSUE_KEY"
var IssueSanitizedSummary = "ISSUE_SANITIZED_SUMMARY"

// Define regex patterns for known template placeholders
var placeholderPatterns = map[string]struct {
	pattern string
	name    string
}{
	IssueType: {
		pattern: fmt.Sprintf(`(?P<%s>\w+)`, IssueType),
		name:    IssueType,
	},

	IssueKey: {
		pattern: fmt.Sprintf(`(?P<%s>\w+-\d+)`, IssueKey),
		name:    IssueKey,
	},
	IssueSanitizedSummary: {
		pattern: fmt.Sprintf(`(?P<%s>[\w-]+)`, IssueSanitizedSummary),
		name:    IssueSanitizedSummary,
	},
}

var fallbackIssueIDPattern = regexp.MustCompile(`(?i)(^|[^a-z0-9])([a-z][a-z0-9_]+-\d+)($|[^a-z0-9])`)
var branchNameUnsafePattern = regexp.MustCompile(`[^a-z0-9._/-]+`)
var branchNameUnderscorePattern = regexp.MustCompile(`_+`)
var branchNameSlashPattern = regexp.MustCompile(`/+`)
var worktreeDirUnsafePattern = regexp.MustCompile(`[^a-z0-9._-]+`)
var worktreeDirDashPattern = regexp.MustCompile(`-+`)

// TODO Is this needed now that we have the issue struct?
type TemplateIssue struct {
	ShortName        string
	Key              string
	Info             string
	SanitizedSummary string
}

// parseTemplateToRegex converts a user-defined template into a regex pattern
func parseTemplateToRegex(branchTemplate string) string {
	templateData := TemplateIssue{
		ShortName:        placeholderPatterns[IssueType].pattern,
		Key:              placeholderPatterns[IssueKey].pattern,
		Info:             placeholderPatterns[IssueKey].pattern,
		SanitizedSummary: placeholderPatterns[IssueSanitizedSummary].pattern,
	}
	// Render template as a go template passing templateData
	t := template.New("branch")
	t, err := t.Parse(branchTemplate)
	if err != nil {
		return ""
	}
	var data bytes.Buffer
	err = t.Execute(&data, struct {
		Issue TemplateIssue
	}{Issue: templateData})
	if err != nil {
		return ""
	}

	// Add anchors to match the entire string
	return "^" + data.String() + "$"
}

// extractValues uses regex to match and extract values based on the template
func extractValues(template, input string) (map[string]string, error) {
	regexPattern := parseTemplateToRegex(template)
	re := regexp.MustCompile(regexPattern)

	matches := re.FindStringSubmatch(input)
	if len(matches) == 0 {
		return nil, fmt.Errorf("no matches found for input: %s", input)
	}

	result := make(map[string]string)
	for i, name := range re.SubexpNames() {
		if i != 0 && name != "" {
			result[name] = matches[i]
		}
	}

	return result, nil
}

func (g *git) GetIssueId() (string, error) {
	branch, err := g.GetCurrentBranch()
	if err != nil {
		return "", err
	}

	branchTemplate := g.GetConfigString("branchTemplate")
	var templateErr error
	if strings.TrimSpace(branchTemplate) != "" {
		values, err := extractValues(branchTemplate, branch)
		if err != nil {
			templateErr = err
		} else {
			issueID, ok := values[IssueKey]
			if ok && strings.TrimSpace(issueID) != "" {
				return normalizeIssueID(issueID), nil
			}
		}
	}

	issueID, ok := extractIssueIDFromBranchName(branch)
	if ok {
		return issueID, nil
	}

	if templateErr != nil {
		return "", fmt.Errorf("no issue id found in branch name: %s: %w", branch, templateErr)
	}
	return "", fmt.Errorf("no issue id found in branch name: %s", branch)
}

func extractIssueIDFromBranchName(branch string) (string, bool) {
	matches := fallbackIssueIDPattern.FindAllStringSubmatch(branch, -1)
	for _, match := range matches {
		if len(match) < 3 {
			continue
		}
		candidate := strings.TrimSpace(match[2])
		if candidate == "" {
			continue
		}
		return normalizeIssueID(candidate), true
	}

	return "", false
}

func normalizeIssueID(issueID string) string {
	clean := strings.TrimSpace(issueID)
	parts := strings.SplitN(clean, "-", 2)
	if len(parts) != 2 {
		return clean
	}

	return strings.ToUpper(parts[0]) + "-" + parts[1]
}

func isSSHRemoteURL(remoteURL string) bool {
	trimmed := strings.TrimSpace(remoteURL)
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "ssh://") || strings.HasPrefix(lower, "git+ssh://") {
		return true
	}
	if strings.Contains(trimmed, "://") {
		return false
	}
	colonIdx := strings.Index(trimmed, ":")
	if colonIdx <= 1 {
		return false
	}
	hostPart := trimmed[:colonIdx]
	return !strings.ContainsAny(hostPart, "/\\")
}

func (g *git) authForRemote(remoteURL string) (transport.AuthMethod, error) {
	if isSSHRemoteURL(remoteURL) {
		return nil, nil
	}
	credentials, err := g.credentialProvider.GetCredentials(remoteURL)
	if err != nil {
		return nil, fmt.Errorf("failed to get credentials: %w", err)
	}
	if credentials == nil {
		return nil, nil
	}
	return credentials, nil
}

// GetCredentials returns HTTP Basic Auth credentials for the given remote URL by invoking git credential fill
func (e *execCredentialProvider) GetCredentials(remoteURL string) (*http.BasicAuth, error) {
	if isSSHRemoteURL(remoteURL) {
		return nil, nil
	}

	cmd := exec.Command("git", "credential", "fill")
	cmd.Env = gitNonInteractiveEnv()
	if e.dir != "" {
		cmd.Dir = e.dir
	}

	input := fmt.Sprintf("url=%s\n\n", remoteURL)
	stdin := bytes.NewBufferString(input)
	var stdout bytes.Buffer
	var stderr bytes.Buffer

	cmd.Stdin = stdin
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		stderrOutput := strings.TrimSpace(stderr.String())
		if stderrOutput == "" {
			return nil, fmt.Errorf(
				"git credential helper failed in non-interactive mode for %s: %w",
				remoteURL,
				err,
			)
		}
		return nil, fmt.Errorf(
			"git credential helper failed in non-interactive mode for %s: %s",
			remoteURL,
			stderrOutput,
		)
	}

	// Parse the output which is in key=value format
	credentials := make(map[string]string)
	scanner := bufio.NewScanner(&stdout)
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "=", 2)
		if len(parts) == 2 {
			credentials[parts[0]] = parts[1]
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("failed to read git credential output for %s: %w", remoteURL, err)
	}

	username := credentials["username"]
	password := credentials["password"]

	if username == "" || password == "" {
		return nil, fmt.Errorf(
			"no usable git credentials found for %s in non-interactive mode; "+
				"configure a credential helper or authenticate with Git before running fotingo",
			remoteURL,
		)
	}
	if looksLikeCredentialPrompt(username) || looksLikeCredentialPrompt(password) {
		return nil, fmt.Errorf(
			"git credential helper returned interactive prompt text instead of stored credentials for %s; "+
				"configure a credential helper or authenticate with Git before running fotingo",
			remoteURL,
		)
	}

	return &http.BasicAuth{
		Username: username,
		Password: password,
	}, nil
}

func looksLikeCredentialPrompt(value string) bool {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return false
	}

	return strings.HasPrefix(trimmed, "Username for '") || strings.HasPrefix(trimmed, "Password for '")
}

// firstRemoteURL returns the first configured URL for a remote, if available.
func firstRemoteURL(remoteRef *gogit.Remote) string {
	if remoteRef == nil {
		return ""
	}
	config := remoteRef.Config()
	if config == nil || len(config.URLs) == 0 {
		return ""
	}
	return strings.TrimSpace(config.URLs[0])
}

// worktreeRoot returns the filesystem root for the repository worktree.
func (g *git) worktreeRoot() (string, error) {
	worktree, err := g.repo.Worktree()
	if err != nil {
		return "", fmt.Errorf("failed to get worktree: %w", err)
	}

	return worktree.Filesystem.Root(), nil
}

// getRemoteURLFromGitCommand resolves a remote URL using the git CLI in the current worktree.
func (g *git) getRemoteURLFromGitCommand(remote string) (string, error) {
	worktreeRoot, err := g.worktreeRoot()
	if err != nil {
		return "", err
	}

	stdout, stderr, err := execGitCommand(worktreeRoot, gitNonInteractiveEnv(), "remote", "get-url", remote)
	if err != nil {
		if stderr == "" {
			return "", fmt.Errorf("failed to inspect remote %s: %w", remote, err)
		}
		return "", fmt.Errorf("failed to inspect remote %s: %s", remote, stderr)
	}
	if stdout == "" {
		return "", fmt.Errorf("remote %s has no configured URL", remote)
	}

	return stdout, nil
}

// getConfiguredRemote resolves a usable remote, falling back to git CLI inspection when needed.
func (g *git) getConfiguredRemote(remote string) (*gogit.Remote, string, error) {
	remote = strings.TrimSpace(remote)
	if remote == "" {
		return nil, "", fmt.Errorf("git remote is not configured")
	}

	if remoteRef, err := g.repo.Remote(remote); err == nil {
		remoteURL := firstRemoteURL(remoteRef)
		if remoteURL == "" {
			return nil, "", fmt.Errorf("remote %s has no configured URL", remote)
		}
		return remoteRef, remoteURL, nil
	}

	remoteURL, err := g.getRemoteURLFromGitCommand(remote)
	if err != nil {
		return nil, "", fmt.Errorf("failed to get remote %s: %w", remote, err)
	}

	return gogit.NewRemote(g.repo.Storer, &gogitConfig.RemoteConfig{
		Name:  remote,
		URLs:  []string{remoteURL},
		Fetch: []gogitConfig.RefSpec{gogitConfig.RefSpec(fmt.Sprintf("+refs/heads/*:refs/remotes/%s/*", remote))},
	}), remoteURL, nil
}

// fetch fetches updates from the specified remote repository
func (g *git) fetch(remote string) error {
	remoteRef, remoteURL, err := g.getConfiguredRemote(remote)
	if err != nil {
		return err
	}

	auth, err := g.authForRemote(remoteURL)
	if err != nil {
		return err
	}

	err = remoteRef.Fetch(&gogit.FetchOptions{
		RemoteName: remote,
		Auth:       auth,
	})

	if err == gogit.NoErrAlreadyUpToDate {
		return nil
	}

	if err != nil {
		return fmt.Errorf("failed to fetch from remote: %w", err)
	}

	return nil
}

// branchExists checks if a branch exists in the repository (local or remote)
func (g *git) branchExists(branchName string) (bool, error) {
	// First check local branches
	branches, err := g.repo.Branches()
	if err != nil {
		return false, fmt.Errorf("failed to list branches: %w", err)
	}

	exists := false
	err = branches.ForEach(func(ref *plumbing.Reference) error {
		if ref.Name().Short() == branchName {
			exists = true
			return nil
		}
		return nil
	})

	if err != nil {
		return false, fmt.Errorf("failed to iterate branches: %w", err)
	}

	if exists {
		return true, nil
	}

	// Then check cached remote branches first to avoid unnecessary network calls.
	remote := g.GetConfigString("remote")
	remoteBranchRef := plumbing.NewRemoteReferenceName(remote, branchName)
	if _, err := g.repo.Reference(remoteBranchRef, true); err == nil {
		return true, nil
	}

	remoteBranches, err := g.repo.References()
	if err != nil {
		return false, fmt.Errorf("failed to list remote references: %w", err)
	}
	remotePrefix := fmt.Sprintf("refs/remotes/%s/", remote)
	hasCachedRemoteRefs := false
	err = remoteBranches.ForEach(func(ref *plumbing.Reference) error {
		if strings.HasPrefix(ref.Name().String(), remotePrefix) {
			hasCachedRemoteRefs = true
			return storer.ErrStop
		}
		return nil
	})
	if err != nil && err != storer.ErrStop {
		return false, fmt.Errorf("failed to inspect remote references: %w", err)
	}
	if hasCachedRemoteRefs {
		return false, nil
	}

	// No cached refs available, fetch and check remote branches.
	err = g.fetch(remote)
	if err != nil {
		return false, fmt.Errorf("failed to fetch from remote: %w", err)
	}

	remoteBranches, err = g.repo.References()
	if err != nil {
		return false, fmt.Errorf("failed to list remote references: %w", err)
	}

	err = remoteBranches.ForEach(func(ref *plumbing.Reference) error {
		if ref.Name().Short() == fmt.Sprintf("%s/%s", remote, branchName) {
			exists = true
			return nil
		}
		return nil
	})

	if err != nil {
		return false, fmt.Errorf("failed to iterate remote references: %w", err)
	}

	return exists, nil
}

// GetDefaultBranch returns the default branch (usually main or master) of the repository
func (g *git) GetDefaultBranch() (string, error) {
	remote := strings.TrimSpace(g.GetConfigString("remote"))
	if remote == "" {
		return "", fmt.Errorf("git remote is not configured")
	}

	if branch, ok := g.getCachedRemoteDefaultBranch(remote); ok {
		return branch, nil
	}

	branch, err := g.getRemoteDefaultBranchFromSymref(remote)
	if err != nil {
		return "", err
	}

	if cacheErr := g.cacheRemoteDefaultBranch(remote, branch); cacheErr != nil {
		(*g.messages) <- fmt.Sprintf("Failed to cache remote HEAD for %s: %s", remote, cacheErr)
	}

	return branch, nil
}

func (g *git) getCachedRemoteDefaultBranch(remote string) (string, bool) {
	cachedHeadRefName := plumbing.ReferenceName(fmt.Sprintf("refs/remotes/%s/HEAD", remote))
	headRef, err := g.repo.Reference(cachedHeadRefName, false)
	if err != nil || headRef.Type() != plumbing.SymbolicReference {
		return "", false
	}

	target := normalizeDefaultBranchName(remote, headRef.Target().Short())
	if target == "" || target == "HEAD" {
		return "", false
	}

	return target, true
}

func (g *git) cacheRemoteDefaultBranch(remote, branch string) error {
	branch = strings.TrimSpace(branch)
	if branch == "" {
		return fmt.Errorf("default branch is required")
	}

	return g.repo.Storer.SetReference(plumbing.NewSymbolicReference(
		plumbing.ReferenceName(fmt.Sprintf("refs/remotes/%s/HEAD", remote)),
		plumbing.NewRemoteReferenceName(remote, branch),
	))
}

func (g *git) getRemoteDefaultBranchFromSymref(remote string) (string, error) {
	worktreeRoot, err := g.worktreeRoot()
	if err != nil {
		return "", err
	}

	stdout, stderr, err := execGitCommand(worktreeRoot, gitNonInteractiveEnv(), "ls-remote", "--symref", remote, "HEAD")
	if err != nil {
		if stderr == "" {
			return "", fmt.Errorf("failed to inspect remote %s HEAD: %w", remote, err)
		}
		return "", fmt.Errorf("failed to inspect remote %s HEAD: %s", remote, stderr)
	}

	branch, err := parseRemoteHeadBranchSymref(stdout)
	if err != nil {
		return "", fmt.Errorf("failed to parse remote %s HEAD branch: %w", remote, err)
	}

	return branch, nil
}

func parseRemoteHeadBranchSymref(output string) (string, error) {
	scanner := bufio.NewScanner(strings.NewReader(output))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "ref: ") {
			continue
		}

		fields := strings.Fields(line)
		if len(fields) < 3 || fields[2] != "HEAD" {
			return "", fmt.Errorf("remote HEAD branch is unavailable")
		}

		branch := strings.TrimSpace(strings.TrimPrefix(fields[1], "refs/heads/"))
		if branch == "" || branch == "(unknown)" {
			return "", fmt.Errorf("remote HEAD branch is unavailable")
		}
		return branch, nil
	}

	if err := scanner.Err(); err != nil {
		return "", fmt.Errorf("failed to read remote output: %w", err)
	}

	return "", fmt.Errorf("HEAD symref line not found")
}

func gitNonInteractiveEnv() []string {
	env := os.Environ()
	env = setEnvValue(env, "GIT_TERMINAL_PROMPT", "0")
	env = setEnvValue(env, "GCM_INTERACTIVE", "Never")
	env = setEnvValue(env, "GIT_ASKPASS", "echo")
	env = setEnvValue(env, "SSH_ASKPASS", "echo")
	return env
}

func setEnvValue(env []string, key, value string) []string {
	prefix := key + "="
	for i, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			env[i] = prefix + value
			return env
		}
	}

	return append(env, prefix+value)
}

func normalizeRepositoryStateError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, plumbing.ErrReferenceNotFound) || strings.Contains(err.Error(), "reference not found") {
		return fmt.Errorf("repository has no commits yet; create an initial commit first")
	}
	return err
}

func normalizeDefaultBranchName(remote, branch string) string {
	normalized := strings.TrimSpace(branch)
	normalized = strings.TrimPrefix(normalized, "refs/heads/")
	normalized = strings.TrimPrefix(normalized, fmt.Sprintf("%s/", remote))
	return normalized
}

func (g *git) CreateIssueBranch(issue *jira.Issue) (string, error) {
	branchName, defaultBranch, remote, err := g.prepareIssueBranch(issue)
	if err != nil {
		return "", err
	}

	// Get the worktree to create the branch
	worktree, err := g.repo.Worktree()
	if err != nil {
		return "", fmt.Errorf("failed to get worktree: %w", err)
	}

	branchRef, err := g.resolveDefaultBranchReference(remote, defaultBranch)
	if err != nil {
		return "", err
	}

	// TODO If there are modified files, create a stash with them
	// TODO Check if the branch already exists

	(*g.messages) <- fmt.Sprintf("Creating branch %s for issue %s", branchName, issue.Key)

	// Create and checkout the new branch from the default branch
	err = worktree.Checkout(&gogit.CheckoutOptions{
		Hash:   branchRef.Hash(),
		Branch: plumbing.NewBranchReferenceName(branchName),
		Create: true,
	})

	if err != nil {
		return "", fmt.Errorf("failed to create branch %s: %w", branchName, err)
	}

	return branchName, nil
}

func (g *git) CreateIssueWorktreeBranch(issue *jira.Issue, options WorktreeOptions) (string, string, error) {
	branchName, defaultBranch, remote, err := g.prepareIssueBranch(issue)
	if err != nil {
		return "", "", err
	}

	worktreeRoot, err := g.worktreeRoot()
	if err != nil {
		return "", "", err
	}

	worktreePath, err := issueWorktreePath(worktreeRoot, branchName, options)
	if err != nil {
		return "", "", err
	}
	if err := os.MkdirAll(filepath.Dir(worktreePath), 0755); err != nil {
		return "", "", fmt.Errorf("failed to create worktree parent directory %s: %w", filepath.Dir(worktreePath), err)
	}
	if _, statErr := os.Stat(worktreePath); statErr == nil {
		return "", "", fmt.Errorf("worktree path %s already exists", worktreePath)
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return "", "", fmt.Errorf("failed to inspect worktree path %s: %w", worktreePath, statErr)
	}

	startPoint := fmt.Sprintf("%s/%s", remote, defaultBranch)
	(*g.messages) <- fmt.Sprintf("Creating worktree %s for branch %s", worktreePath, branchName)
	stdout, stderr, err := execGitCommand(
		worktreeRoot,
		gitNonInteractiveEnv(),
		"worktree",
		"add",
		"-b",
		branchName,
		worktreePath,
		startPoint,
	)
	if err != nil {
		if stderr == "" {
			stderr = stdout
		}
		if stderr == "" {
			return "", "", fmt.Errorf("failed to create worktree %s: %w", worktreePath, err)
		}
		return "", "", fmt.Errorf("failed to create worktree %s: %s", worktreePath, stderr)
	}

	return branchName, worktreePath, nil
}

// ListWorktrees returns local worktree paths and checked-out branches.
func (g *git) ListWorktrees() ([]WorktreeInfo, error) {
	worktreeRoot, err := g.worktreeRoot()
	if err != nil {
		return nil, err
	}

	stdout, stderr, err := execGitCommand(worktreeRoot, gitNonInteractiveEnv(), "worktree", "list", "--porcelain")
	if err != nil {
		return nil, fmt.Errorf("failed to list worktrees: %w", err)
	}
	if stderr != "" {
		return nil, fmt.Errorf("failed to list worktrees: %s", stderr)
	}

	return parseWorktreeList(stdout), nil
}

// IsWorktreeClean reports whether the given worktree has no uncommitted changes.
func (g *git) IsWorktreeClean(path string) (bool, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return false, fmt.Errorf("worktree path is required")
	}
	stdout, stderr, err := execGitCommand(path, gitNonInteractiveEnv(), "status", "--porcelain")
	if err != nil {
		return false, fmt.Errorf("failed to inspect worktree %s: %w", path, err)
	}
	if stderr != "" {
		return false, fmt.Errorf("failed to inspect worktree %s: %s", path, stderr)
	}
	return strings.TrimSpace(stdout) == "", nil
}

// RebaseWorktree rebases the worktree's checked-out branch onto baseRef.
func (g *git) RebaseWorktree(path string, baseRef string) error {
	path = strings.TrimSpace(path)
	baseRef = strings.TrimSpace(baseRef)
	if path == "" {
		return fmt.Errorf("worktree path is required")
	}
	if baseRef == "" {
		return fmt.Errorf("base ref is required")
	}
	_, stderr, err := execGitCommand(path, gitNonInteractiveEnv(), "rebase", baseRef)
	if err != nil {
		if stderr != "" {
			return fmt.Errorf("failed to rebase worktree %s onto %s: %s", path, baseRef, stderr)
		}
		return fmt.Errorf("failed to rebase worktree %s onto %s: %w", path, baseRef, err)
	}
	return nil
}

// PushWorktreeBranch pushes a worktree branch, optionally with force-with-lease.
func (g *git) PushWorktreeBranch(path string, branch string, forceWithLease bool) error {
	path = strings.TrimSpace(path)
	branch = strings.TrimSpace(branch)
	if path == "" {
		return fmt.Errorf("worktree path is required")
	}
	if branch == "" {
		return fmt.Errorf("branch is required")
	}
	args := []string{"push"}
	if forceWithLease {
		args = append(args, "--force-with-lease")
	}
	args = append(args, "origin", branch)
	_, stderr, err := execGitCommand(path, gitNonInteractiveEnv(), args...)
	if err != nil {
		if stderr != "" {
			return fmt.Errorf("failed to push branch %s from worktree %s: %s", branch, path, stderr)
		}
		return fmt.Errorf("failed to push branch %s from worktree %s: %w", branch, path, err)
	}
	return nil
}

func parseWorktreeList(output string) []WorktreeInfo {
	var worktrees []WorktreeInfo
	current := WorktreeInfo{}
	flush := func() {
		if strings.TrimSpace(current.Path) != "" {
			worktrees = append(worktrees, current)
		}
		current = WorktreeInfo{}
	}

	for _, line := range strings.Split(strings.ReplaceAll(output, "\r\n", "\n"), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			flush()
			continue
		}
		switch {
		case strings.HasPrefix(line, "worktree "):
			if current.Path != "" {
				flush()
			}
			current.Path = strings.TrimSpace(strings.TrimPrefix(line, "worktree "))
		case strings.HasPrefix(line, "branch "):
			branch := strings.TrimSpace(strings.TrimPrefix(line, "branch "))
			current.Branch = strings.TrimPrefix(branch, "refs/heads/")
		}
	}
	flush()
	return worktrees
}

// FetchDefaultBranch refreshes remote tracking refs for the configured default branch.
func (g *git) FetchDefaultBranch() error {
	defaultBranch, err := g.GetDefaultBranch()
	if err != nil {
		return fmt.Errorf("failed to get default branch: %w", err)
	}

	remote := strings.TrimSpace(g.GetConfigString("remote"))
	if remote == "" {
		return fmt.Errorf("git remote is not configured")
	}

	localHash, hasLocalRef, err := g.getLocalRemoteBranchHash(remote, defaultBranch)
	if err != nil {
		return fmt.Errorf("failed to inspect default branch reference: %w", err)
	}

	if hasLocalRef {
		remoteHash, err := g.getRemoteBranchTipHash(remote, defaultBranch)
		if err == nil && remoteHash == localHash {
			(*g.messages) <- fmt.Sprintf("Default branch %s is already current", defaultBranch)
			return nil
		}
	}

	return g.fetchDefaultBranchRef(remote, defaultBranch)
}

func (g *git) prepareIssueBranch(issue *jira.Issue) (string, string, string, error) {
	branchName, err := g.buildBranchName(issue)
	if err != nil {
		return "", "", "", err
	}

	defaultBranch, err := g.GetDefaultBranch()
	if err != nil {
		return "", "", "", fmt.Errorf("failed to get default branch: %w", err)
	}

	exists, err := g.branchExists(branchName)
	if err != nil {
		return "", "", "", fmt.Errorf("failed to check if branch exists: %w", err)
	}
	if exists {
		return "", "", "", fmt.Errorf("branch %s already exists", branchName)
	}

	remote := strings.TrimSpace(g.GetConfigString("remote"))
	if remote == "" {
		return "", "", "", fmt.Errorf("git remote is not configured")
	}

	return branchName, defaultBranch, remote, nil
}

func (g *git) resolveDefaultBranchReference(remote, defaultBranch string) (*plumbing.Reference, error) {
	remoteDefaultRef := plumbing.NewRemoteReferenceName(remote, defaultBranch)
	branchRef, err := g.repo.Reference(remoteDefaultRef, true)
	if err == nil {
		return branchRef, nil
	}

	branchRef, err = g.repo.Reference(plumbing.NewBranchReferenceName(defaultBranch), true)
	if err == nil {
		return branchRef, nil
	}

	if err := g.fetchDefaultBranchRef(remote, defaultBranch); err != nil {
		(*g.messages) <- fmt.Sprintf("Failed to refresh default branch %s from remote %s: %s", defaultBranch, remote, err)
		return nil, fmt.Errorf("failed to refresh default branch reference: %w", err)
	}

	branchRef, err = g.repo.Reference(remoteDefaultRef, true)
	if err != nil {
		(*g.messages) <- fmt.Sprintf("Failed to get default branch reference: %s", err)
		return nil, fmt.Errorf("failed to get default branch reference: %w", err)
	}

	return branchRef, nil
}

func (g *git) getLocalRemoteBranchHash(remote, branch string) (plumbing.Hash, bool, error) {
	ref, err := g.repo.Reference(plumbing.NewRemoteReferenceName(remote, branch), true)
	if err == nil {
		return ref.Hash(), true, nil
	}
	if errors.Is(err, plumbing.ErrReferenceNotFound) || strings.Contains(err.Error(), "reference not found") {
		return plumbing.ZeroHash, false, nil
	}
	return plumbing.ZeroHash, false, err
}

func (g *git) getRemoteBranchTipHash(remote, branch string) (plumbing.Hash, error) {
	worktreeRoot, err := g.worktreeRoot()
	if err != nil {
		return plumbing.ZeroHash, err
	}

	refName := fmt.Sprintf("refs/heads/%s", branch)
	stdout, stderr, err := execGitCommand(worktreeRoot, gitNonInteractiveEnv(), "ls-remote", "--refs", remote, refName)
	if err != nil {
		if stderr == "" {
			return plumbing.ZeroHash, fmt.Errorf("failed to inspect remote branch %s on %s: %w", branch, remote, err)
		}
		return plumbing.ZeroHash, fmt.Errorf("failed to inspect remote branch %s on %s: %s", branch, remote, stderr)
	}

	hash, err := parseRemoteRefHash(stdout, refName)
	if err != nil {
		return plumbing.ZeroHash, err
	}

	return hash, nil
}

func parseRemoteRefHash(output string, refName string) (plumbing.Hash, error) {
	scanner := bufio.NewScanner(strings.NewReader(output))
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 2 || fields[1] != refName {
			continue
		}
		return plumbing.NewHash(fields[0]), nil
	}

	if err := scanner.Err(); err != nil {
		return plumbing.ZeroHash, fmt.Errorf("failed to read remote ref output: %w", err)
	}

	return plumbing.ZeroHash, fmt.Errorf("remote ref %s not found", refName)
}

func (g *git) fetchDefaultBranchRef(remote, defaultBranch string) error {
	worktreeRoot, err := g.worktreeRoot()
	if err != nil {
		return err
	}

	(*g.messages) <- fmt.Sprintf("Fetching branch %s from remote %s", defaultBranch, remote)
	refspec := fmt.Sprintf(
		"refs/heads/%s:refs/remotes/%s/%s",
		defaultBranch,
		remote,
		defaultBranch,
	)
	_, stderr, err := execGitCommand(
		worktreeRoot,
		gitNonInteractiveEnv(),
		"fetch",
		"--no-tags",
		remote,
		refspec,
	)
	if err != nil {
		if stderr != "" {
			return fmt.Errorf("failed to fetch from remote: %s", stderr)
		}
		return fmt.Errorf("failed to fetch from remote: %w", err)
	}

	if _, err := g.repo.Reference(plumbing.NewRemoteReferenceName(remote, defaultBranch), true); err != nil {
		return fmt.Errorf("failed to get default branch reference: %w", err)
	}

	return nil
}

func issueWorktreePath(worktreeRoot, branchName string, options WorktreeOptions) (string, error) {
	root := strings.TrimSpace(worktreeRoot)
	if root == "" {
		return "", fmt.Errorf("worktree root is required")
	}

	friendlyBranch := directoryFriendlyBranchName(branchName)
	if friendlyBranch == "" {
		return "", fmt.Errorf("failed to derive worktree directory name from branch %s", branchName)
	}

	parent := strings.TrimSpace(options.ParentPath)
	if parent == "" {
		parent = filepath.Dir(root)
	} else if !filepath.IsAbs(parent) {
		parent = filepath.Join(root, parent)
	}

	return filepath.Join(parent, fmt.Sprintf("%s-%s", issueWorktreeDirectoryPrefix, friendlyBranch)), nil
}

func directoryFriendlyBranchName(branchName string) string {
	normalized := strings.ToLower(strings.TrimSpace(branchName))
	normalized = strings.ReplaceAll(normalized, "/", "-")
	normalized = strings.ReplaceAll(normalized, "\\", "-")
	normalized = worktreeDirUnsafePattern.ReplaceAllString(normalized, "-")
	normalized = worktreeDirDashPattern.ReplaceAllString(normalized, "-")
	return strings.Trim(normalized, "-.")
}

func sanitizeBranchName(branchName string) string {
	normalized := strings.ToLower(strings.TrimSpace(branchName))
	normalized = branchNameUnsafePattern.ReplaceAllString(normalized, "_")
	normalized = branchNameUnderscorePattern.ReplaceAllString(normalized, "_")
	normalized = branchNameSlashPattern.ReplaceAllString(normalized, "/")

	parts := strings.Split(normalized, "/")
	cleanParts := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.Trim(part, "._-")
		if part == "" {
			continue
		}
		cleanParts = append(cleanParts, part)
	}

	return strings.Join(cleanParts, "/")
}

func (g *git) buildBranchName(issue *jira.Issue) (string, error) {
	branchTemplate := g.GetConfigString("branchTemplate")
	if branchTemplate == "" {
		return "", fmt.Errorf("branch template not configured")
	}

	t, err := template.New("branch").Parse(branchTemplate)
	if err != nil {
		return "", fmt.Errorf("failed to parse branch template: %w", err)
	}

	var data bytes.Buffer
	err = t.Execute(&data, struct {
		Issue *jira.Issue
	}{Issue: issue})
	if err != nil {
		return "", fmt.Errorf("failed to execute branch template: %w", err)
	}

	branchName := sanitizeBranchName(data.String())
	if branchName == "" {
		return "", fmt.Errorf("failed to build branch name from template")
	}

	// Trim branch name to 244 characters to avoid git reference name issues
	if len(branchName) > 244 {
		branchName = branchName[:244]
	}

	return branchName, nil
}

// Push pushes the current branch to the remote with upstream tracking
func (g *git) Push() error {
	remote := g.GetConfigString("remote")

	currentBranch, err := g.GetCurrentBranch()
	if err != nil {
		return fmt.Errorf("failed to get current branch: %w", err)
	}

	remoteRef, remoteURL, err := g.getConfiguredRemote(remote)
	if err != nil {
		return err
	}

	auth, err := g.authForRemote(remoteURL)
	if err != nil {
		return err
	}

	(*g.messages) <- fmt.Sprintf("Pushing branch %s to remote %s", currentBranch, remote)

	refSpec := gogitConfig.RefSpec(fmt.Sprintf(
		"refs/heads/%s:refs/heads/%s",
		currentBranch,
		currentBranch,
	))

	err = remoteRef.Push(&gogit.PushOptions{
		RemoteName: remote,
		RefSpecs:   []gogitConfig.RefSpec{refSpec},
		Auth:       auth,
	})

	if err != nil && err != gogit.NoErrAlreadyUpToDate {
		return fmt.Errorf("failed to push to remote: %w", err)
	}

	if setErr := g.setBranchUpstream(remote, currentBranch); setErr != nil {
		return fmt.Errorf("failed to set upstream for branch %s: %w", currentBranch, setErr)
	}

	if err == gogit.NoErrAlreadyUpToDate {
		(*g.messages) <- "Branch is already up to date"
		return nil
	}

	return nil
}

func (g *git) setBranchUpstream(remote, branch string) error {
	repoConfig, err := g.repo.Config()
	if err != nil {
		return fmt.Errorf("failed to read repository config: %w", err)
	}

	if repoConfig.Branches == nil {
		repoConfig.Branches = make(map[string]*gogitConfig.Branch)
	}

	branchConfig, ok := repoConfig.Branches[branch]
	if !ok || branchConfig == nil {
		branchConfig = &gogitConfig.Branch{Name: branch}
		repoConfig.Branches[branch] = branchConfig
	}

	branchConfig.Remote = remote
	branchConfig.Merge = plumbing.NewBranchReferenceName(branch)

	if err := g.repo.SetConfig(repoConfig); err != nil {
		return fmt.Errorf("failed to write repository config: %w", err)
	}

	(*g.messages) <- fmt.Sprintf("Set upstream for %s to %s/%s", branch, remote, branch)
	return nil
}

// StashChanges stashes uncommitted changes with the provided message, including untracked files
func (g *git) StashChanges(message string) error {
	worktree, err := g.repo.Worktree()
	if err != nil {
		return fmt.Errorf("failed to get worktree: %w", err)
	}

	// go-git does not have native stash support, so we use the git command directly
	// This includes untracked files (-u flag)
	cmd := exec.Command("git", "stash", "push", "-u", "-m", message)
	cmd.Dir = worktree.Filesystem.Root()

	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	(*g.messages) <- fmt.Sprintf("Stashing changes: %s", message)

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("failed to stash changes: %w: %s", err, stderr.String())
	}

	return nil
}

// PopStash pops the most recent stash
func (g *git) PopStash() error {
	worktree, err := g.repo.Worktree()
	if err != nil {
		return fmt.Errorf("failed to get worktree: %w", err)
	}

	// go-git does not have native stash support, so we use the git command directly
	cmd := exec.Command("git", "stash", "pop")
	cmd.Dir = worktree.Filesystem.Root()

	var stderr bytes.Buffer
	cmd.Stderr = &stderr

	(*g.messages) <- "Popping stash"

	if err := cmd.Run(); err != nil {
		return fmt.Errorf("failed to pop stash: %w: %s", err, stderr.String())
	}

	return nil
}

// HasUncommittedChanges checks if there are uncommitted changes (staged or unstaged)
func (g *git) HasUncommittedChanges() (bool, error) {
	worktree, err := g.repo.Worktree()
	if err != nil {
		return false, fmt.Errorf("failed to get worktree: %w", err)
	}

	status, err := worktree.Status()
	if err != nil {
		return false, fmt.Errorf("failed to get worktree status: %w", err)
	}

	globalIgnoreMatcher, err := g.loadGlobalIgnoreMatcher()
	if err != nil {
		return false, fmt.Errorf("failed to load global gitignore patterns: %w", err)
	}

	for path, fileStatus := range status {
		if fileStatus == nil {
			continue
		}

		if fileStatus.Staging == gogit.Unmodified && fileStatus.Worktree == gogit.Unmodified {
			continue
		}

		// Keep tracked/staged changes authoritative and only filter untracked noise.
		if !isGlobalIgnoreCandidate(fileStatus) {
			return true, nil
		}

		isDir, err := isPathDir(worktree.Filesystem, path)
		if err != nil {
			return false, fmt.Errorf("failed to inspect %q: %w", path, err)
		}

		if !matchesGitIgnore(globalIgnoreMatcher, path, isDir) {
			return true, nil
		}
	}

	return false, nil
}

// HasStashableChanges reports whether tracked or staged changes should trigger start auto-stash.
func (g *git) HasStashableChanges() (bool, error) {
	worktreeRoot, err := g.worktreeRoot()
	if err != nil {
		return false, err
	}

	stdout, stderr, err := execGitCommand(
		worktreeRoot,
		gitNonInteractiveEnv(),
		"status",
		"--porcelain",
		"--untracked-files=no",
	)
	if err != nil {
		if stderr != "" {
			return false, fmt.Errorf("failed to get worktree status: %s", stderr)
		}
		return false, fmt.Errorf("failed to get worktree status: %w", err)
	}

	return strings.TrimSpace(stdout) != "", nil
}

func (g *git) loadGlobalIgnoreMatcher() (gitignore.Matcher, error) {
	patterns, err := gitignore.LoadGlobalPatterns(osfs.New("/"))
	if err != nil {
		return nil, err
	}
	if len(patterns) == 0 {
		return nil, nil
	}

	return gitignore.NewMatcher(patterns), nil
}

func isGlobalIgnoreCandidate(fileStatus *gogit.FileStatus) bool {
	return fileStatus.Worktree == gogit.Untracked &&
		(fileStatus.Staging == gogit.Untracked || fileStatus.Staging == gogit.Unmodified)
}

func isPathDir(filesystem billy.Filesystem, path string) (bool, error) {
	fileInfo, err := filesystem.Stat(path)
	if err == nil {
		return fileInfo.IsDir(), nil
	}
	if errorsIsNotExist(err) {
		return false, nil
	}
	return false, err
}

func matchesGitIgnore(matcher gitignore.Matcher, path string, isDir bool) bool {
	if matcher == nil {
		return false
	}

	cleanPath := filepath.ToSlash(filepath.Clean(path))
	segments := strings.Split(cleanPath, "/")
	return matcher.Match(segments, isDir)
}

func errorsIsNotExist(err error) bool {
	return err != nil && (os.IsNotExist(err) || errors.Is(err, fs.ErrNotExist))
}

// GetCommitsSince returns commits since the given reference
func (g *git) GetCommitsSince(ref string) ([]Commit, error) {
	// Get HEAD first so empty repositories return a clear error.
	head, err := g.repo.Head()
	if err != nil {
		return nil, fmt.Errorf("failed to get HEAD: %w", normalizeRepositoryStateError(err))
	}

	// Resolve the reference to a hash
	refHash, err := g.repo.ResolveRevision(plumbing.Revision(ref))
	if err != nil {
		return nil, fmt.Errorf("failed to resolve reference %s: %w", ref, err)
	}

	// Get commit iterator starting from HEAD
	commitIter, err := g.repo.Log(&gogit.LogOptions{
		From: head.Hash(),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to get commit log: %w", err)
	}

	var commits []Commit
	reachedRef := false
	err = commitIter.ForEach(func(c *object.Commit) error {
		// Stop when we reach the reference commit
		if c.Hash == *refHash {
			reachedRef = true
			return storer.ErrStop
		}

		additions, deletions := getCommitLineStats(c)
		commits = append(commits, Commit{
			Hash:      c.Hash.String(),
			Message:   strings.TrimSpace(c.Message),
			Author:    c.Author.Name,
			Additions: additions,
			Deletions: deletions,
		})

		return nil
	})

	if err != nil {
		return nil, fmt.Errorf("failed to iterate commits: %w", err)
	}

	// A ref that is not an ancestor of HEAD (e.g. a stale local copy of a
	// force-pushed branch) is never reached, and the walk would return the
	// whole history.
	if !reachedRef {
		return nil, fmt.Errorf("reference %s (%s) is not an ancestor of HEAD", ref, refHash)
	}

	return commits, nil
}

func getCommitLineStats(commit *object.Commit) (int, int) {
	stats, err := commit.Stats()
	if err != nil {
		return 0, 0
	}

	additions := 0
	deletions := 0
	for _, stat := range stats {
		additions += stat.Addition
		deletions += stat.Deletion
	}

	return additions, deletions
}

// DoesBranchExistInRemote checks if a branch exists on the remote
func (g *git) DoesBranchExistInRemote(branch string) (bool, error) {
	remote := g.GetConfigString("remote")

	remoteRef, remoteURL, err := g.getConfiguredRemote(remote)
	if err != nil {
		return false, err
	}

	auth, err := g.authForRemote(remoteURL)
	if err != nil {
		return false, err
	}

	refs, err := remoteRef.List(&gogit.ListOptions{
		Auth: auth,
	})
	if err != nil {
		return false, fmt.Errorf("failed to list remote refs: %w", err)
	}

	branchRefName := plumbing.NewBranchReferenceName(branch)
	for _, ref := range refs {
		if ref.Name() == branchRefName {
			return true, nil
		}
	}

	return false, nil
}

// GetCommitsSinceDefaultBranch returns commits since the current branch diverged from the default branch
func (g *git) GetCommitsSinceDefaultBranch() ([]Commit, error) {
	defaultBranch, err := g.GetDefaultBranch()
	if err != nil {
		return nil, fmt.Errorf("failed to get default branch: %w", err)
	}

	remote := g.GetConfigString("remote")
	remoteRef := fmt.Sprintf("%s/%s", remote, defaultBranch)
	remoteHash, err := g.repo.ResolveRevision(plumbing.Revision(remoteRef))
	if err != nil {
		return nil, fmt.Errorf("failed to resolve remote reference %s: %w", remoteRef, err)
	}

	head, err := g.repo.Head()
	if err != nil {
		return nil, fmt.Errorf("failed to get HEAD: %w", normalizeRepositoryStateError(err))
	}

	headCommit, err := g.repo.CommitObject(head.Hash())
	if err != nil {
		return nil, fmt.Errorf("failed to resolve HEAD commit: %w", err)
	}

	defaultCommit, err := g.repo.CommitObject(*remoteHash)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve default branch commit %s: %w", remoteRef, err)
	}

	mergeBases, err := headCommit.MergeBase(defaultCommit)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve merge base with %s: %w", remoteRef, err)
	}
	if len(mergeBases) == 0 {
		return nil, fmt.Errorf("failed to resolve merge base with %s: no common ancestor", remoteRef)
	}

	return g.GetCommitsSince(mergeBases[0].Hash.String())
}

// issueIDPatternInCommit matches Jira-style issue IDs in commit messages (e.g., "PROJECT-123")
var issueIDPatternInCommit = regexp.MustCompile(`\b([A-Z][A-Z0-9_]+-\d+)\b`)

// GetIssuesFromCommits extracts unique issue IDs from commit messages
// It looks for patterns like "fixes PROJECT-123", "PROJECT-123", etc.
func (g *git) GetIssuesFromCommits(commits []Commit) []string {
	seen := make(map[string]struct{})
	var issues []string

	for _, commit := range commits {
		matches := issueIDPatternInCommit.FindAllStringSubmatch(commit.Message, -1)
		for _, match := range matches {
			if len(match) > 1 {
				issueID := strings.ToUpper(match[1])
				if _, exists := seen[issueID]; !exists {
					seen[issueID] = struct{}{}
					issues = append(issues, issueID)
				}
			}
		}
	}

	return issues
}

func repoWorkingDir(repo *gogit.Repository) (string, error) {
	worktree, err := repo.Worktree()
	if err != nil {
		return "", fmt.Errorf("failed to get worktree: %w", err)
	}

	return worktree.Filesystem.Root(), nil
}

const gitDirName = ".git"

func isUnsupportedWorktreeConfigError(err error) bool {
	return strings.Contains(strings.ToLower(err.Error()), "worktreeconfig") &&
		(errors.Is(err, gogit.ErrUnknownExtension) ||
			errors.Is(err, gogit.ErrUnsupportedExtensionRepositoryFormatVersion))
}

func setRepositoryField(repo *gogit.Repository, name string, value any) {
	field := reflect.ValueOf(repo).Elem().FieldByName(name)
	reflect.NewAt(field.Type(), unsafe.Pointer(field.UnsafeAddr())).Elem().Set(reflect.ValueOf(value))
}

// go-git v5.17.0 rejects repositories that enable extensions.worktreeConfig.
// Build the repository directly so linked worktrees remain usable until upstream supports it.
func openRepositorySkippingWorktreeConfigValidation(path string, detect bool) (*gogit.Repository, error) {
	dot, wt, err := dotGitToFilesystems(path, detect)
	if err != nil {
		return nil, err
	}

	if _, err := dot.Stat(""); err != nil {
		if os.IsNotExist(err) {
			return nil, gogit.ErrRepositoryNotExists
		}

		return nil, err
	}

	repositoryFS := billy.Filesystem(dot)
	commonDir, err := dotGitCommonDirectory(dot)
	if err != nil {
		return nil, err
	}
	if commonDir != nil {
		repositoryFS = storagefsdotgit.NewRepositoryFilesystem(dot, commonDir)
	}

	st := filesystem.NewStorage(repositoryFS, cache.NewObjectLRUDefault())
	if _, err := st.Reference(plumbing.HEAD); err == plumbing.ErrReferenceNotFound {
		return nil, gogit.ErrRepositoryNotExists
	} else if err != nil {
		return nil, err
	}

	repo := &gogit.Repository{Storer: st}
	setRepositoryField(repo, "wt", wt)
	setRepositoryField(repo, "r", make(map[string]*gogit.Remote))

	return repo, nil
}

func dotGitToFilesystems(path string, detect bool) (dot, wt billy.Filesystem, err error) {
	if path, err = filepath.Abs(path); err != nil {
		return nil, nil, err
	}

	var fs billy.Filesystem
	var fi os.FileInfo
	for {
		fs = osfs.New(path)

		pathInfo, err := fs.Stat("/")
		if !os.IsNotExist(err) {
			if pathInfo == nil {
				return nil, nil, err
			}
			if !pathInfo.IsDir() && detect {
				fs = osfs.New(filepath.Dir(path))
			}
		}

		fi, err = fs.Stat(gitDirName)
		if err == nil {
			break
		}
		if !os.IsNotExist(err) {
			return nil, nil, err
		}
		if detect {
			if parentDir := filepath.Dir(path); parentDir != path {
				path = parentDir
				continue
			}
		}

		return fs, nil, nil
	}

	if fi.IsDir() {
		dot, err = fs.Chroot(gitDirName)
		return dot, fs, err
	}

	dot, err = dotGitFileToFilesystem(path, fs)
	if err != nil {
		return nil, nil, err
	}

	return dot, fs, nil
}

func dotGitFileToFilesystem(path string, fs billy.Filesystem) (billy.Filesystem, error) {
	f, err := fs.Open(gitDirName)
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = f.Close()
	}()

	b, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}

	line := string(b)
	const prefix = "gitdir: "
	if !strings.HasPrefix(line, prefix) {
		return nil, fmt.Errorf(".git file has no %s prefix", prefix)
	}

	gitDir := strings.Split(line[len(prefix):], "\n")[0]
	gitDir = strings.TrimSpace(gitDir)
	if filepath.IsAbs(gitDir) {
		return osfs.New(gitDir), nil
	}

	return osfs.New(fs.Join(path, gitDir)), nil
}

func dotGitCommonDirectory(dot billy.Filesystem) (billy.Filesystem, error) {
	f, err := dot.Open("commondir")
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() {
		_ = f.Close()
	}()

	b, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	if len(b) == 0 {
		return nil, nil
	}

	path := strings.TrimSpace(string(b))
	var commonDir billy.Filesystem
	if filepath.IsAbs(path) {
		commonDir = osfs.New(path)
	} else {
		commonDir = osfs.New(filepath.Join(dot.Root(), path))
	}
	if _, err := commonDir.Stat(""); err != nil {
		if os.IsNotExist(err) {
			return nil, gogit.ErrRepositoryIncomplete
		}

		return nil, err
	}

	return commonDir, nil
}

// findClosestRepository finds the closest Git repository to the given path and returns a Repository instance
// of it
func findClosestRepository(path string) (*gogit.Repository, error) {
	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("failed to get absolute path: %w", err)
	}

	for {
		repo, err := gogit.PlainOpenWithOptions(absPath, &gogit.PlainOpenOptions{
			DetectDotGit:          true,
			EnableDotGitCommonDir: true,
		})
		if err == nil {
			return repo, nil
		}
		if isUnsupportedWorktreeConfigError(err) {
			return openRepositorySkippingWorktreeConfigValidation(absPath, true)
		}
		if !errors.Is(err, gogit.ErrRepositoryNotExists) {
			return nil, err
		}

		// Move up one directory
		parentDir := filepath.Dir(absPath)
		// Reached the root directory
		if parentDir == absPath {
			return nil, fmt.Errorf("no Git repository found in %s or any parent directory", path)
		}
		absPath = parentDir
	}
}

// New returns a new instance of a Git client in the current working directory.
// It supports linked worktrees and keeps credential helper lookups rooted at the
// active worktree, including repositories that enable extensions.worktreeConfig.
func New(cfg *viper.Viper, messages *chan string) (Git, error) {
	if cfg == nil {
		return nil, fmt.Errorf("config cannot be nil")
	}
	if messages == nil {
		return nil, fmt.Errorf("messages channel cannot be nil")
	}

	configurableService := &config.ViperConfigurableService{Config: cfg, Prefix: "git"}
	dir, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	repo, err := findClosestRepository(dir)
	// TODO Make this work outside a git repo (maybe storing a flag?)
	if err != nil {
		return nil, err
	}
	worktreeDir, err := repoWorkingDir(repo)
	if err != nil {
		return nil, err
	}
	return &git{
		ViperConfigurableService: configurableService,
		repo:                     repo,
		messages:                 messages,
		credentialProvider:       &execCredentialProvider{dir: worktreeDir},
	}, nil
}

// NewWithCredentialProvider returns a new Git client with a custom credential provider.
// This is useful for testing functions that require credentials without invoking git credential fill.
func NewWithCredentialProvider(cfg *viper.Viper, messages *chan string, cp CredentialProvider) (Git, error) {
	if cfg == nil {
		return nil, fmt.Errorf("config cannot be nil")
	}
	if messages == nil {
		return nil, fmt.Errorf("messages channel cannot be nil")
	}
	if cp == nil {
		return nil, fmt.Errorf("credential provider cannot be nil")
	}

	configurableService := &config.ViperConfigurableService{Config: cfg, Prefix: "git"}
	dir, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	repo, err := findClosestRepository(dir)
	if err != nil {
		return nil, err
	}
	return &git{
		ViperConfigurableService: configurableService,
		repo:                     repo,
		messages:                 messages,
		credentialProvider:       cp,
	}, nil
}
