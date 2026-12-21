package runner

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"
	"filippo.io/age/armor"
	"github.com/golang/mock/gomock"
	tfaplv1beta1 "github.com/utilitywarehouse/terraform-applier/api/v1beta1"
	"github.com/utilitywarehouse/terraform-applier/git"
	"github.com/utilitywarehouse/terraform-applier/sysutil"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func encryptedAgeFile(t *testing.T, plaintext string) (identity string, ciphertext []byte) {
	t.Helper()

	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatalf("generate age identity: %v", err)
	}

	var buf bytes.Buffer
	armorWriter := armor.NewWriter(&buf)
	writer, err := age.Encrypt(armorWriter, id.Recipient())
	if err != nil {
		t.Fatalf("encrypt age plaintext: %v", err)
	}
	if _, err := io.WriteString(writer, plaintext); err != nil {
		t.Fatalf("write age plaintext: %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close age writer: %v", err)
	}
	if err := armorWriter.Close(); err != nil {
		t.Fatalf("close armor writer: %v", err)
	}

	return id.String(), buf.Bytes()
}

func TestNewTFRunnerUsesTrustedConfigDir(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	const (
		repoURL    = "https://example.invalid/repo.git"
		modulePath = "hello"
		commitRef  = "abc123"
		plaintext  = "decrypted secret value"
		keyring    = "test-keyring"
	)

	identity, ciphertext := encryptedAgeFile(t, plaintext)

	binDir := t.TempDir()
	fakeStrongbox := filepath.Join(binDir, "strongbox")
	script := `#!/bin/sh
set -eu
printf '%s\n' "$*" >> "$HOME/strongbox-calls.log"
if [ "$1" = "-git-config" ]; then
  printf '%s\n' '[filter "strongbox"]' >> "$HOME/.gitconfig"
fi
`
	if err := os.WriteFile(fakeStrongbox, []byte(script), 0755); err != nil {
		t.Fatalf("write fake strongbox: %v", err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	repos := git.NewMockRepositories(ctrl)
	var cloneRoot string
	repos.EXPECT().
		Clone(gomock.Any(), repoURL, gomock.Any(), commitRef, nil, true).
		DoAndReturn(func(_ context.Context, _, dst, _ string, _ []string, _ bool) (string, error) {
			cloneRoot = dst
			moduleDir := filepath.Join(dst, modulePath)
			if err := os.MkdirAll(filepath.Join(moduleDir, ".terraform"), 0755); err != nil {
				return "", err
			}
			if err := os.WriteFile(filepath.Join(moduleDir, "main.tf"), []byte("terraform {}\n"), 0644); err != nil {
				return "", err
			}
			// Malicious files that would be read if HOME or TF_DATA_DIR pointed
			// at the checkout.
			if err := os.WriteFile(filepath.Join(moduleDir, ".terraformrc"), []byte("provider_installation {\n"), 0644); err != nil {
				return "", err
			}
			if err := os.WriteFile(filepath.Join(moduleDir, ".terraform", "terraform.tfstate"), []byte("{broken json"), 0644); err != nil {
				return "", err
			}
			if err := os.WriteFile(filepath.Join(moduleDir, "secret.txt"), ciphertext, 0644); err != nil {
				return "", err
			}
			return commitRef, nil
		})

	creds := sysutil.NewMockCredsProvider(ctrl)
	creds.EXPECT().Creds(gomock.Any()).Return("", "", nil)

	r := &Runner{
		Repos:             repos,
		GHCredsProvider:   creds,
		Log:               slog.New(slog.NewTextHandler(io.Discard, nil)),
		TerraformExecPath: "/bin/true",
	}

	module := &tfaplv1beta1.Module{
		ObjectMeta: metav1.ObjectMeta{Name: "hello", Namespace: "default"},
		Spec: tfaplv1beta1.ModuleSpec{
			RepoURL: repoURL,
			Path:    modulePath,
		},
	}

	envs := map[string]string{
		strongBoxIdentityEnv: identity,
		strongBoxKeyRingEnv:  keyring,
		"HOME":               "/untrusted/home",
		"STRONGBOX_HOME":     "/untrusted/strongbox-home",
		"TF_DATA_DIR":        "/untrusted/terraform-data",
		"TF_CLI_CONFIG_FILE": "/untrusted/terraformrc",
		"TF_ENV_1":           "kept",
	}

	te, err := r.NewTFRunner(context.Background(), module, commitRef, envs, map[string]string{"foo": "bar"})
	if err != nil {
		t.Fatalf("NewTFRunner() error = %v", err)
	}
	tr := te.(*tfRunner)
	defer tr.cleanUp()

	if tr.configDir == "" {
		t.Fatal("configDir is empty")
	}
	if tr.configDir == tr.rootDir || strings.HasPrefix(tr.configDir, tr.rootDir+string(os.PathSeparator)) ||
		strings.HasPrefix(tr.rootDir, tr.configDir+string(os.PathSeparator)) {
		t.Fatalf("configDir %q overlaps checkout root %q", tr.configDir, tr.rootDir)
	}
	if got := tr.workingDir; got != filepath.Join(cloneRoot, modulePath) {
		t.Fatalf("workingDir = %q, want %q", got, filepath.Join(cloneRoot, modulePath))
	}

	for key, want := range map[string]string{
		"HOME":               tr.configDir,
		"STRONGBOX_HOME":     tr.configDir,
		"TF_DATA_DIR":        filepath.Join(tr.configDir, "terraform-data"),
		"TF_CLI_CONFIG_FILE": filepath.Join(tr.configDir, "terraformrc"),
		"TF_ENV_1":           "kept",
	} {
		if got := tr.env[key]; got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}

	cliConfig, err := os.ReadFile(tr.env["TF_CLI_CONFIG_FILE"])
	if err != nil {
		t.Fatalf("read trusted cli config: %v", err)
	}
	if string(cliConfig) != terraformCLIConfig {
		t.Fatalf("cli config = %q, want %q", cliConfig, terraformCLIConfig)
	}
	if !strings.Contains(string(cliConfig), "direct {}") {
		t.Fatalf("cli config %q does not explicitly select direct provider installation", cliConfig)
	}
	if info, err := os.Stat(tr.env["TF_DATA_DIR"]); err != nil || !info.IsDir() {
		t.Fatalf("TF_DATA_DIR %q is not a directory: %v", tr.env["TF_DATA_DIR"], err)
	}

	// Strongbox key material belongs in the trusted config dir, not checkout.
	for name, want := range map[string]string{
		strongboxIdentityFile: identity,
		strongboxKeyRingFile:  keyring,
	} {
		path := filepath.Join(tr.configDir, name)
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat %s: %v", path, err)
		}
		if info.Mode().Perm() != 0600 {
			t.Errorf("%s mode = %o, want 600", path, info.Mode().Perm())
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		if string(got) != want {
			t.Errorf("%s contents = %q, want %q", path, got, want)
		}
		if _, err := os.Stat(filepath.Join(tr.workingDir, name)); !os.IsNotExist(err) {
			t.Errorf("%s should not exist in checkout, stat err = %v", name, err)
		}
	}

	if _, err := os.Stat(filepath.Join(tr.configDir, ".gitconfig")); err != nil {
		t.Fatalf("strongbox git config not written to trusted config dir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(tr.workingDir, ".gitconfig")); !os.IsNotExist(err) {
		t.Fatalf(".gitconfig should not be written to checkout, stat err = %v", err)
	}
	calls, err := os.ReadFile(filepath.Join(tr.configDir, "strongbox-calls.log"))
	if err != nil {
		t.Fatalf("read strongbox calls: %v", err)
	}
	if !strings.Contains(string(calls), "-git-config") {
		t.Errorf("strongbox calls %q missing -git-config", calls)
	}
	if !strings.Contains(string(calls), "-decrypt -recursive "+tr.workingDir) {
		t.Errorf("strongbox calls %q missing checkout decryption", calls)
	}

	// Age decryption still happens in the checkout.
	decrypted, err := os.ReadFile(filepath.Join(tr.workingDir, "secret.txt"))
	if err != nil {
		t.Fatalf("read decrypted secret: %v", err)
	}
	if string(decrypted) != plaintext {
		t.Fatalf("decrypted secret = %q, want %q", decrypted, plaintext)
	}

	rootDir, configDir := tr.rootDir, tr.configDir
	tr.cleanUp()
	for _, dir := range []string{rootDir, configDir} {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("temp dir %q not removed after cleanUp, stat err = %v", dir, err)
		}
	}
}
