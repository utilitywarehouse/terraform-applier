package prplanner

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/utilitywarehouse/git-mirror/giturl"
	"github.com/utilitywarehouse/git-mirror/repopool"
	"github.com/utilitywarehouse/git-mirror/repository"
	tfaplv1beta1 "github.com/utilitywarehouse/terraform-applier/api/v1beta1"
	"github.com/utilitywarehouse/terraform-applier/git"
	"github.com/utilitywarehouse/terraform-applier/runner"
	"github.com/utilitywarehouse/terraform-applier/sysutil"
	"k8s.io/apimachinery/pkg/types"

	"sigs.k8s.io/controller-runtime/pkg/client"
)

type Planner struct {
	ClusterEnvName string
	GitMirror      repopool.Config
	ClusterClt     client.Client
	Repos          git.Repositories
	RedisClient    sysutil.RedisInterface
	Runner         runner.RunnerInterface
	github         GithubInterface
	Interval       time.Duration
	Log            *slog.Logger
	WebserverURL   string
}

func (p *Planner) Init(ctx context.Context, ghApp sysutil.CredsProvider, ch <-chan *redis.Message) error {
	p.github = &gitHubClient{
		rootURL: "https://api.github.com",
		http: &http.Client{
			Timeout: 15 * time.Second,
		},
		credsProvider: ghApp,
	}

	if ch != nil {
		go p.processRedisKeySetMsg(ctx, ch)
	}

	go p.StartPRPoll(ctx)

	return nil
}

func (p *Planner) StartPRPoll(ctx context.Context) {
	p.Log.Info("starting PR Poller")
	defer p.Log.Error("stopping PR Poller")

	ticker := time.NewTicker(p.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			kubeModuleList := &tfaplv1beta1.ModuleList{}
			if err := p.ClusterClt.List(ctx, kubeModuleList); err != nil {
				p.Log.Error("error retrieving list of modules", "error", err)
				continue
			}

			for _, repoConf := range p.GitMirror.Repositories {
				repo, err := giturl.Parse(repoConf.Remote)
				if err != nil {
					p.Log.Error("unable to parse repo url", "url", repoConf.Remote, "error", err)
					continue
				}

				// Make a GraphQL query to fetch all open Pull Requests from Github
				prs, err := p.github.openPRs(ctx, repo.Path, repo.Repo)
				if err != nil {
					p.Log.Error("error getting a list of open PRs:", "url", repo.Path, "error", err)
					continue
				}

				// Loop through all open PRs
				for _, pr := range prs {
					p.processPullRequest(ctx, pr, kubeModuleList)
				}
			}
		}
	}
}

func (p *Planner) processPullRequest(ctx context.Context, pr *pr, kubeModuleList *tfaplv1beta1.ModuleList) {
	// Skip cross-repository PRs so untrusted fork code is never planned.
	if pr.IsCrossRepository {
		p.Log.Debug("skipping cross-repository pull request", "repo", pr.BaseRepository.Name, "pr", pr.Number)
		return
	}
	// A PR run must reference an immutable commit SHA. Passing a branch or
	// UI-supplied ref would let Git resolve an attacker-controlled name in the
	// base repository mirror.
	if !repository.IsFullCommitHash(pr.HeadRefOid) {
		p.Log.Debug("skipping pull request without a valid head commit", "repo", pr.BaseRepository.Name, "pr", pr.Number, "headRefOid", pr.HeadRefOid)
		return
	}
	if pr.Closed && !pr.Merged {
		return
	}
	// only process recently updated PR
	if time.Since(pr.UpdatedAt) > 24*time.Hour {
		return
	}

	// the mirror may not have fetched the PR head yet; retry on the next poll
	if err := p.Repos.ObjectExists(ctx, pr.BaseRepository.URL, pr.HeadRefOid); err != nil {
		p.Log.Debug("PR head commit not yet in mirror", "repo", pr.BaseRepository.URL, "commit", pr.HeadRefOid, "pr", pr.Number)
		return
	}

	// get list of commits and changed file for the PR head commit
	commitsInfo, err := p.Repos.BranchCommits(ctx, pr.BaseRepository.URL, pr.HeadRefOid)
	if err != nil {
		p.Log.Error("unable to commit info", "repo", pr.BaseRepository.URL, "commit", pr.HeadRefOid, "pr", pr.Number, "error", err)
		return
	}

	// verify if PR belongs to module based on files changed
	prModules, err := p.getPRModuleList(pr, commitsInfo, kubeModuleList)
	if err != nil {
		p.Log.Error("error getting a list of modules in PR", "repo", pr.BaseRepository.Name, "pr", pr.Number, "error", err)
		return
	}

	if len(prModules) == 0 {
		// no modules are affected by this PR
		return
	}

	// only process manual comment request for draft PRs
	skipCommitRun := pr.IsDraft

	if len(prModules) > 5 {
		skipCommitRun = true
	}

	if skipCommitRun {
		// add limit msg comment if not already added
		if !isAutoPlanDisabledCommentPosted(pr.Comments.Nodes) {
			comment := prComment{Body: autoPlanDisabledTml + embedMetadata(CommentMetadata{Type: MsgTypeAutoPlanDisabled})}
			_, err := p.github.postComment(ctx, pr.BaseRepository.Owner.Login, pr.BaseRepository.Name, 0, pr.Number, comment)
			if err != nil {
				p.Log.Error("unable to post limit reached msg", "err", err)
			}
		}
	}

	// ensure plan requests
	p.ensurePlanRequests(ctx, pr, commitsInfo, prModules, skipCommitRun)

	p.uploadRequestOutput(ctx, pr)
}

func (p *Planner) getPRModuleList(pr *pr, commitsInfo []repository.CommitInfo, kubeModules *tfaplv1beta1.ModuleList) ([]types.NamespacedName, error) {
	var modulesUpdated []types.NamespacedName

	for _, kubeModule := range kubeModules.Items {
		if ok, _ := giturl.SameRawURL(kubeModule.Spec.RepoURL, pr.BaseRepository.URL); !ok {
			continue
		}

		updated := false
		for _, commit := range commitsInfo {
			if isModuleUpdated(&kubeModule, commit) {
				updated = true
				break
			}
		}

		if !updated {
			continue
		}

		// default value of RepoRef is 'HEAD', which is normally a master branch
		if kubeModule.Spec.RepoRef != pr.BaseRefName &&
			pr.BaseRefName != "master" && pr.BaseRefName != "main" {
			continue
		}

		modulesUpdated = append(modulesUpdated, kubeModule.NamespacedName())
	}

	return modulesUpdated, nil
}

// isModuleUpdated reports whether the commit touched a file inside the module path.
// Matching stops at directory boundaries so that a module at "one" is not
// considered updated by a change to a sibling module at "one-extra".
func isModuleUpdated(module *tfaplv1beta1.Module, commit repository.CommitInfo) bool {
	modulePath := strings.TrimSuffix(module.Spec.Path, "/")
	for _, file := range commit.ChangedFiles {
		if modulePath == "" || file == modulePath || strings.HasPrefix(file, modulePath+"/") {
			return true
		}
	}
	return false
}

func isModuleUpdatedInCommits(module *tfaplv1beta1.Module, commitsInfo []repository.CommitInfo) bool {
	for _, commit := range commitsInfo {
		if isModuleUpdated(module, commit) {
			return true
		}
	}
	return false
}
