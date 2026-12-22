package runner

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"filippo.io/age"
	"filippo.io/age/armor"
)

const strongboxKeyRingFile string = ".strongbox_keyring"
const strongboxIdentityFile string = ".strongbox_identity"

func ensureDecryption(ctx context.Context, configDir, checkoutDir string, sbKeyringData string, sbIdentityData string) error {
	if sbKeyringData == "" && sbIdentityData == "" {
		return nil
	}

	// HOME is also used to setup git config in trusted config dir
	// its also used for strongbox decryption
	runEnv := []string{
		fmt.Sprintf("HOME=%s", configDir),
		fmt.Sprintf("STRONGBOX_HOME=%s", configDir),
		fmt.Sprintf("PATH=%s", os.Getenv("PATH")),
	}

	// setup git config via `strongbox -git-config`
	if err := setupGitConfigForSB(ctx, configDir, runEnv); err != nil {
		return err
	}

	if sbIdentityData != "" {
		// create strongbox identity file this will also be used by
		// terraform to decrypt remote module secrets using git/SB
		identityPath := filepath.Join(configDir, strongboxIdentityFile)
		if err := os.WriteFile(identityPath, []byte(sbIdentityData), 0600); err != nil {
			return fmt.Errorf("error writing sb identity file %w", err)
		}

		if err := strongboxAgeRecursiveDecrypt(checkoutDir, sbIdentityData); err != nil {
			return fmt.Errorf("error decrypting via age err:%w", err)
		}
	}

	if sbKeyringData != "" {
		// create strongbox keyRing file this will also be used by
		// terraform to decrypt remote module secrets using git/SB
		keyRingPath := filepath.Join(configDir, strongboxKeyRingFile)
		if err := os.WriteFile(keyRingPath, []byte(sbKeyringData), 0600); err != nil {
			return fmt.Errorf("error writing sb keyring file %w", err)
		}

		// ensure local siv decryption if any
		if err := runStrongboxDecryption(ctx, checkoutDir, runEnv); err != nil {
			return fmt.Errorf("error decrypting via siv err:%w", err)
		}
	}

	return nil
}

// setupGitConfigForSB will setup git filters in the trusted config dir
func setupGitConfigForSB(ctx context.Context, configDir string, runEnv []string) error {
	s := exec.CommandContext(ctx, "strongbox", "-git-config")
	s.Dir = configDir
	s.Env = runEnv
	// force kill cmd & child process 5 seconds after sending it sigterm (when ctx is cancelled/timed out)
	s.WaitDelay = 5 * time.Second

	stderr, err := s.CombinedOutput()
	if err != nil {
		return fmt.Errorf("error running strongbox -git-config  stderr:%s err:%w", stderr, err)
	}

	return nil
}

// runStrongboxDecryption will try to decrypt files in cwd using given keyRing file
// make sure HOME or STRONGBOX_HOME is set in runEnv
func runStrongboxDecryption(ctx context.Context, path string, runEnv []string) error {
	s := exec.CommandContext(ctx, "strongbox", "-decrypt", "-recursive", path)
	s.Dir = path
	s.Env = runEnv
	// force kill cmd & child process 5 seconds after sending it sigterm (when ctx is cancelled/timed out)
	s.WaitDelay = 5 * time.Second

	stderr, err := s.CombinedOutput()
	if err != nil {
		return fmt.Errorf("error running strongbox -decrypt stderr:%s err:%w", stderr, err)
	}

	return nil
}

func strongboxAgeRecursiveDecrypt(path, sbIdentityData string) error {
	identities, err := age.ParseIdentities(strings.NewReader(sbIdentityData))
	if err != nil {
		return fmt.Errorf("error parsing age identity file err:%w", err)
	}

	return filepath.Walk(path, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}

		if info.IsDir() {
			// skip .git directory
			if info.Name() == ".git" {
				return fs.SkipDir
			}
			return nil
		}

		file, err := os.OpenFile(path, os.O_RDWR, 0644)
		if err != nil {
			return err
		}
		defer file.Close()

		in, err := io.ReadAll(file)
		if err != nil {
			return err
		}

		if !strings.HasPrefix(string(in), armor.Header) {
			return nil
		}

		armorReader := armor.NewReader(bytes.NewReader(in))
		ar, err := age.Decrypt(armorReader, identities...)
		if err != nil {
			return err
		}

		if _, err := file.Seek(0, io.SeekStart); err != nil {
			return err
		}

		n, err := io.Copy(file, ar)
		if err != nil {
			return err
		}

		return file.Truncate(n)
	})
}
