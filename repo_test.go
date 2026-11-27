package repo_test

import (
	"os/exec"
	"testing"
)

func TestGitignoreSecrets(t *testing.T) {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skipf("git is unavailable: %v", err)
	}

	paths := []string{
		".env",
		".env.local",
		"infra/terraform/core/terraform.tfstate",
		"infra/terraform/core/terraform.tfstate.backup",
		"infra/terraform/core/prod.tfvars",
		"infra/terraform/core/.terraform/plugin",
	}
	for _, path := range paths {
		t.Run(path, func(t *testing.T) {
			output, err := exec.Command(git, "check-ignore", "-q", path).CombinedOutput()
			if err != nil {
				t.Fatalf("expected git to ignore %q: %v\n%s", path, err, output)
			}
		})
	}
}
