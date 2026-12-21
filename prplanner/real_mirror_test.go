package prplanner

import (
	"context"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/golang/mock/gomock"
	"github.com/utilitywarehouse/git-mirror/repopool"
	"github.com/utilitywarehouse/git-mirror/repository"
	tfaplv1beta1 "github.com/utilitywarehouse/terraform-applier/api/v1beta1"
	"github.com/utilitywarehouse/terraform-applier/runner"
	"github.com/utilitywarehouse/terraform-applier/sysutil"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func Test_processPullRequest_realMirror(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// git-mirror lowercases its remote URL, so keep the local upstream path
	// lowercase to avoid tripping over case-sensitive temp directory names.
	tmpDir, err := os.MkdirTemp("", "mirror-test-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(tmpDir) })
	home := tmpDir
	gitEnv := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + home,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
	}

	runGit := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		if dir != "" {
			cmd.Dir = dir
		}
		cmd.Env = gitEnv
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}

	upstream := filepath.Join(tmpDir, "upstream")
	runGit("", "init", "-q", "-b", "main", upstream)
	runGit(upstream, "config", "user.name", "test")
	runGit(upstream, "config", "user.email", "test@example.com")

	writeFile := func(relPath, content string) {
		t.Helper()
		fullPath := filepath.Join(upstream, relPath)
		if err := os.MkdirAll(filepath.Dir(fullPath), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fullPath, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}

	writeFile("modules/one/main.tf", "# base\n")
	runGit(upstream, "add", ".")
	runGit(upstream, "commit", "-q", "-m", "base")

	runGit(upstream, "checkout", "-q", "-b", "pull/7/head")
	writeFile("modules/one/main.tf", "# pinned branch\n")
	runGit(upstream, "add", ".")
	runGit(upstream, "commit", "-q", "-m", "pinned branch change")
	pinnedSHA := runGit(upstream, "rev-parse", "HEAD")

	runGit(upstream, "checkout", "-q", "main")
	runGit(upstream, "checkout", "-q", "-b", "pull-ref-source")
	writeFile("modules/one/main.tf", "# pull ref\n")
	runGit(upstream, "add", ".")
	runGit(upstream, "commit", "-q", "-m", "pull ref change")
	pullSHA := runGit(upstream, "rev-parse", "HEAD")
	runGit(upstream, "update-ref", "refs/pull/7/head", pullSHA)
	runGit(upstream, "checkout", "-q", "main")

	remote := "file://" + upstream
	mirrorRoot := filepath.Join(home, "mirror")
	repos, err := repopool.New(ctx, repopool.Config{
		Defaults: repopool.DefaultConfig{
			Root:          mirrorRoot,
			Interval:      time.Second,
			MirrorTimeout: 10 * time.Second,
			GitGC:         "always",
		},
		Repositories: []repository.Config{{Remote: remote}},
	}, slog.Default(), "git", gitEnv)
	if err != nil {
		t.Fatalf("unable to create repo pool: %v", err)
	}
	if err := repos.MirrorAll(ctx, 10*time.Second); err != nil {
		t.Fatalf("unable to mirror test repository: %v", err)
	}

	module := &tfaplv1beta1.Module{
		TypeMeta: metav1.TypeMeta{APIVersion: "terraform-applier.uw.systems/v1beta1", Kind: "Module"},
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "foo",
			Name:      "one",
		},
		Spec: tfaplv1beta1.ModuleSpec{
			RepoURL: remote,
			Path:    "modules/one",
		},
	}
	testScheme := runtime.NewScheme()
	if err := tfaplv1beta1.AddToScheme(testScheme); err != nil {
		t.Fatal(err)
	}
	kubeClient := fake.NewClientBuilder().WithScheme(testScheme).WithObjects(module).Build()

	newPR := func() *pr {
		p := &pr{
			Number:            7,
			BaseRefName:       "main",
			HeadRefName:       "pull/7/head",
			HeadRefOid:        pinnedSHA,
			UpdatedAt:         time.Now().Add(-time.Minute),
			IsCrossRepository: false,
		}
		p.BaseRepository.Name = "upstream"
		p.BaseRepository.URL = remote
		p.BaseRepository.Owner.Login = "owner"
		return p
	}

	t.Run("same-repo PR uses pinned SHA over refs/pull/7/head", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		testRedis := sysutil.NewMockRedisInterface(ctrl)
		testGithub := NewMockGithubInterface(ctrl)
		testRunner := runner.NewMockRunnerInterface(ctrl)
		planner := &Planner{
			ClusterEnvName: "default",
			ClusterClt:     kubeClient,
			Repos:          repos,
			RedisClient:    testRedis,
			Runner:         testRunner,
			github:         testGithub,
			Log:            slog.Default(),
			WebserverURL:   "https://terraform-applier.example.test",
		}

		testRedis.EXPECT().
			PRRun(gomock.Any(), module.NamespacedName(), 7, pinnedSHA).
			Return(nil, sysutil.ErrKeyNotFound)

		testGithub.EXPECT().
			postComment(gomock.Any(), "owner", "upstream", 0, 7, gomock.Any()).
			DoAndReturn(func(_ context.Context, _, _ string, _, _ int, commentBody prComment) (int, error) {
				_, _, _, commitID, _ := parseRequestAcknowledgedMsg(commentBody.Body)
				if commitID != pinnedSHA {
					t.Errorf("acknowledged commit = %s, want pinned SHA %s (pull ref is %s)", commitID, pinnedSHA, pullSHA)
				}
				return 111, nil
			})

		started := make(chan *tfaplv1beta1.Run, 1)
		testRunner.EXPECT().
			Start(gomock.Any(), gomock.Any()).
			DoAndReturn(func(run *tfaplv1beta1.Run, _ chan struct{}) bool {
				started <- run
				return true
			})

		planner.processPullRequest(ctx, newPR(), &tfaplv1beta1.ModuleList{Items: []tfaplv1beta1.Module{*module}})

		select {
		case run := <-started:
			if run.Request.PR == nil || run.Request.PR.HeadSHA != pinnedSHA {
				t.Errorf("run PR head SHA = %+v, want %s", run.Request.PR, pinnedSHA)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("plan run was not started")
		}

		cloneDir := t.TempDir()
		cloneSHA, err := repos.Clone(ctx, remote, cloneDir, pinnedSHA, nil, true)
		if err != nil {
			t.Fatalf("clone by pinned SHA failed: %v", err)
		}
		if cloneSHA != pinnedSHA {
			t.Errorf("clone SHA = %s, want %s", cloneSHA, pinnedSHA)
		}
		got, err := os.ReadFile(filepath.Join(cloneDir, "modules", "one", "main.tf"))
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != "# pinned branch\n" {
			t.Errorf("cloned module content = %q, want pinned branch content", got)
		}
	})
}
