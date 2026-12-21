package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"github.com/hashicorp/terraform-exec/tfexec"
	tfjson "github.com/hashicorp/terraform-json"
	tfaplv1beta1 "github.com/utilitywarehouse/terraform-applier/api/v1beta1"
	"github.com/utilitywarehouse/terraform-applier/sysutil"
)

const (
	strongBoxKeyRingEnv  = "TF_APPLIER_STRONGBOX_KEYRING"
	strongBoxIdentityEnv = "TF_APPLIER_STRONGBOX_IDENTITY"
)

const terraformCLIConfig = `provider_installation {
  direct {}
}
`

//go:generate go run github.com/golang/mock/mockgen -package runner -destination tfexec_mock.go github.com/utilitywarehouse/terraform-applier/runner TFExecuter

type TFExecuter interface {
	init(ctx context.Context, backendConf map[string]string) (string, error)
	plan(ctx context.Context) (bool, string, error)
	showPlanFileRaw(ctx context.Context) (string, error)
	showPlanFileJSON(ctx context.Context) (*tfjson.Plan, error)
	apply(ctx context.Context) (string, error)
	forceUnlock(ctx context.Context, lockID string) (string, error)
	cleanUp()
}

// tfRunner inits, plans and applies terraform modules
type tfRunner struct {
	moduleName      string
	moduleNamespace string
	rootDir         string
	configDir       string
	workingDir      string
	planFileName    string

	tf *tfexec.Terraform

	terraformExecPath string
	env               map[string]string
	lockFileReadOnly  bool
}

func (r *Runner) NewTFRunner(
	ctx context.Context,
	module *tfaplv1beta1.Module,
	runRef string,
	envs map[string]string,
	vars map[string]string,
) (te TFExecuter, err error) {
	// create module temp root to copy repo path to a temporary directory
	tmpRoot, err := os.MkdirTemp("", module.Namespace+"-"+module.Name+"-*")
	if err != nil {
		return nil, fmt.Errorf("unable to create tmp dir %w", err)
	}
	var configDir string

	defer func() {
		// calling function can only run cleanUp() if TFExecuter is successfully created
		// hence cleanup temp repo dir if errored
		if err != nil {
			sysutil.RemoveAll(tmpRoot)
			if configDir != "" {
				sysutil.RemoveAll(configDir)
			}
		}
	}()

	// clone repo to new temp dir so that file doesn't change during run.
	// checkout whole repo as module might contain relative path to modules/files
	// which are outside of its path
	_, err = r.Repos.Clone(ctx, module.Spec.RepoURL, tmpRoot, runRef, nil, true)
	if err != nil {
		return nil, fmt.Errorf("unable copy module's tf files to tmp dir err:%w", err)
	}

	configDir, err = os.MkdirTemp("", module.Namespace+"-"+module.Name+"-config-*")
	if err != nil {
		return nil, fmt.Errorf("unable to create trusted config dir %w", err)
	}

	dataDir, cliConfigPath, err := setupTrustedConfigDir(configDir)
	if err != nil {
		return nil, err
	}

	tfr := &tfRunner{
		moduleName:      module.Name,
		moduleNamespace: module.Namespace,
		rootDir:         tmpRoot,
		configDir:       configDir,
		workingDir:      filepath.Join(tmpRoot, module.Spec.Path),
		planFileName:    "plan.out",

		terraformExecPath: r.TerraformExecPath,
		lockFileReadOnly:  !module.Spec.AllowLockFileUpdates,
	}

	tfr.tf, err = tfexec.NewTerraform(tfr.workingDir, r.TerraformExecPath)
	if err != nil {
		return nil, err
	}

	runEnv := make(map[string]string)
	var strongboxKeyringData string
	var strongboxIdentityData string

	for key := range envs {
		// get SB keyring/Identity data if corresponding ENV is set
		if key == strongBoxKeyRingEnv {
			strongboxKeyringData = envs[key]
			continue
		}
		if key == strongBoxIdentityEnv {
			strongboxIdentityData = envs[key]
			continue
		}
		runEnv[key] = envs[key]
	}

	// Keep git, strongbox and terraform runtime state outside the repository
	// checkout so files from the revision cannot influence trusted config.
	runEnv["HOME"] = tfr.configDir
	// setup SB home for terraform remote module
	runEnv["STRONGBOX_HOME"] = tfr.configDir
	runEnv["TF_DATA_DIR"] = dataDir
	runEnv["TF_CLI_CONFIG_FILE"] = cliConfigPath

	if strongboxKeyringData != "" || strongboxIdentityData != "" {
		err := ensureDecryption(ctx, tfr.configDir, tfr.workingDir, strongboxKeyringData, strongboxIdentityData)
		if err != nil {
			return nil, fmt.Errorf("unable to setup strongbox err:%w", err)
		}
	}

	// setup Github APP token for fetching modules from private repo
	username, password, err := r.GHCredsProvider.Creds(ctx)
	if err != nil {
		r.Log.Error("unable to configure github app token", "err", err)
	}

	if password != "" {
		runEnv["GITHUB_REPO_USERNAME"] = username
		runEnv["GITHUB_REPO_PASSWORD"] = password

		// if SSH cred is not set enforce `https` instead of `ssh` protocol
		if _, ok := runEnv["GIT_SSH_COMMAND"]; !ok {
			if err := enforceHTTPSGithub(tfr.configDir); err != nil {
				r.Log.Error("unable to override git url", "err", err)
			}
		}
	}

	if err := tfr.tf.SetEnv(runEnv); err != nil {
		return nil, fmt.Errorf("unable to set terraform env: %w", err)
	}
	tfr.env = runEnv

	// Setup *.auto.tfvars.json file to auto load TF variables during plan and apply
	jsonBytes, err := json.Marshal(vars)
	if err != nil {
		return nil, fmt.Errorf("unable to json encode variables err:%w", err)
	}

	tfvarFile := filepath.Join(tfr.workingDir, "terraform-applier-generated.auto.tfvars.json")
	if err := os.WriteFile(tfvarFile, jsonBytes, 0644); err != nil {
		return nil, fmt.Errorf("unable to write the data to file %s err:%s", tfvarFile, err)
	}

	return tfr, nil
}

func (te *tfRunner) cleanUp() {
	sysutil.RemoveAll(te.rootDir)
	if te.configDir != "" {
		sysutil.RemoveAll(te.configDir)
	}
}

func setupTrustedConfigDir(configDir string) (dataDir, cliConfigPath string, err error) {
	dataDir = filepath.Join(configDir, "terraform-data")
	if err := os.MkdirAll(dataDir, 0700); err != nil {
		return "", "", fmt.Errorf("unable to create terraform data dir %w", err)
	}

	cliConfigPath = filepath.Join(configDir, "terraformrc")
	if err := os.WriteFile(cliConfigPath, []byte(terraformCLIConfig), 0600); err != nil {
		return "", "", fmt.Errorf("unable to write terraform cli config %w", err)
	}

	return dataDir, cliConfigPath, nil
}

func (te *tfRunner) init(ctx context.Context, backendConf map[string]string) (string, error) {
	var out bytes.Buffer

	cmd := exec.CommandContext(ctx, te.terraformExecPath, te.initArgs(backendConf)...)
	cmd.Dir = te.workingDir
	cmd.Stdout = &out
	cmd.Stderr = &out
	cmd.Env = terraformEnv(te.env)
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = 60 * time.Second
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Pdeathsig: syscall.SIGKILL,
		Setpgid:   true,
	}

	if err := cmd.Run(); err != nil {
		return out.String(), err
	}

	return out.String(), nil
}

// initArgs mirrors the arguments terraform-exec builds for init. terraform-exec
// does not expose -lockfile, so init is run directly instead.
func (te *tfRunner) initArgs(backendConf map[string]string) []string {
	args := []string{"init", "-no-color", "-input=false", "-backend=true", "-get=true", "-upgrade=false"}
	for k, v := range backendConf {
		args = append(args, "-backend-config="+k+"="+v)
	}
	if te.lockFileReadOnly {
		args = append(args, "-lockfile=readonly")
	}
	return args
}

// terraformEnv builds the environment for Terraform commands. It mirrors
// terraform-exec's buildEnv, apart from the user agent.
func terraformEnv(overrides map[string]string) []string {
	env := make(map[string]string, len(overrides)+5)
	maps.Copy(env, overrides)

	if _, ok := env["CHECKPOINT_DISABLE"]; !ok {
		env["CHECKPOINT_DISABLE"] = os.Getenv("CHECKPOINT_DISABLE")
	}
	env["TF_IN_AUTOMATION"] = "1"
	env["TF_LOG"] = ""
	env["TF_LOG_CORE"] = ""
	env["TF_LOG_PATH"] = ""
	env["TF_LOG_PROVIDER"] = ""
	delete(env, "TF_WORKSPACE")

	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	return out
}

func (te *tfRunner) plan(ctx context.Context) (bool, string, error) {
	var out bytes.Buffer
	te.tf.SetStdout(&out)
	te.tf.SetStderr(&out)

	planOut := filepath.Join(te.workingDir, te.planFileName)

	changes, err := te.tf.Plan(ctx, tfexec.Out(planOut))
	if err != nil {
		return changes, out.String(), err
	}
	return changes, out.String(), nil
}

// showPlanFileRaw reads a given plan file and outputs the plan in a
// human-friendly, opaque format.
func (te *tfRunner) showPlanFileRaw(ctx context.Context) (string, error) {
	planOut := filepath.Join(te.workingDir, te.planFileName)
	return te.tf.ShowPlanFileRaw(ctx, planOut)
}

// showPlanFileJSON reads a given plan file and returns the parsed, structured
// JSON plan used as input for OPA policy evaluation.
func (te *tfRunner) showPlanFileJSON(ctx context.Context) (*tfjson.Plan, error) {
	planOut := filepath.Join(te.workingDir, te.planFileName)
	return te.tf.ShowPlanFile(ctx, planOut)
}

func (te *tfRunner) apply(ctx context.Context) (string, error) {
	var out bytes.Buffer
	te.tf.SetStdout(&out)
	te.tf.SetStderr(&out)

	planOut := filepath.Join(te.workingDir, te.planFileName)

	_, err := os.Stat(planOut)
	if err != nil {
		return "", fmt.Errorf("plan output file is required for apply run expected_loc:%s err:%w", planOut, err)
	}

	if err := te.tf.Apply(ctx, tfexec.DirOrPlan(planOut)); err != nil {
		return out.String(), err
	}

	return out.String(), nil
}

func (te *tfRunner) forceUnlock(ctx context.Context, lockID string) (string, error) {
	var out bytes.Buffer

	if err := te.tf.ForceUnlock(ctx, lockID); err != nil {
		return out.String(), err
	}

	return out.String(), nil
}

// enforceHTTPSGithub will push git's `insteadOf` config to override repo remote url
// git@github.com to https://github.com
func enforceHTTPSGithub(configDir string) error {
	gitConfig := filepath.Join(configDir, ".gitconfig")

	// convert ssh urls to https to use token
	urlConfig := `
[url "https://github.com/"]
	insteadOf = git@github.com:
	insteadOf = ssh://git@github.com/
`

	f, err := os.OpenFile(gitConfig, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0644)
	if err != nil {
		return err
	}
	defer f.Close()

	if _, err = f.WriteString(urlConfig); err != nil {
		return err
	}

	return nil
}
