package pool

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/kunchenguid/treehouse/v3/internal/process"
)

func TestDestroyWorktree_ConditionalLease(t *testing.T) {
	for _, state := range []string{"matching", "different", "released", "empty", "container-in-use"} {
		t.Run(state, func(t *testing.T) {
			repo, pool := setupRepo(t)
			lease, err := AcquireLeaseInfo(repo, pool, 1, nil, "finished-task")
			if err != nil {
				t.Fatal(err)
			}
			expected := lease.LeaseID
			if state == "different" {
				expected = strings.Repeat("0", 32)
			}
			if state == "empty" {
				expected = ""
			}
			if state == "released" {
				if err := ReleaseConditional(pool, lease.Path, "", ReleasePreconditions{ExpectedLeaseID: &lease.LeaseID}, nil); err != nil {
					t.Fatal(err)
				}
			}
			runGit(t, lease.Path, "checkout", "-b", "pablosaez/expired-task")
			runGit(t, lease.Path, "commit", "--allow-empty", "-m", "unpublished expired commit")
			container := filepath.Dir(lease.Path)
			if err := os.WriteFile(filepath.Join(container, "local-signing.key"), []byte("synthetic signing input\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			head, err := exec.Command("git", "-C", repo, "rev-parse", "refs/heads/pablosaez/expired-task").Output()
			if err != nil {
				t.Fatal(err)
			}
			for name, content := range map[string]string{"unfinished.txt": "discard local work\n", ".gitignore": "*.env\nnode_modules\n", "private.env": "synthetic private configuration\n"} {
				if err := os.WriteFile(filepath.Join(lease.Path, name), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			external := filepath.Join(t.TempDir(), "outside.env")
			if err := os.WriteFile(external, []byte("external data\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if runtime.GOOS != "windows" {
				if err := os.Symlink(external, filepath.Join(lease.Path, "linked.env")); err != nil {
					t.Fatal(err)
				}
			}
			if state == "container-in-use" {
				oldScan := findProcessesInWorktree
				findProcessesInWorktree = func(target string) ([]process.ProcessInfo, error) {
					if target == filepath.Dir(lease.Path) {
						return []process.ProcessInfo{{PID: int32(os.Getpid()), Name: "active-slot-container"}}, nil
					}
					return nil, nil
				}
				t.Cleanup(func() { findProcessesInWorktree = oldScan })
			}
			result, err := DestroyWorktree(pool, lease.Path, DestroyOptions{
				IncludeLeased: true, IncludeUnlanded: true, ExpectedLeaseID: &expected,
			})
			if state == "matching" {
				if err != nil || len(result.Destroyed) != 1 {
					t.Fatalf("conditional destroy = %#v, %v", result, err)
				}
				if _, err := os.Stat(container); !os.IsNotExist(err) {
					t.Fatalf("expired checkout container remains: %v", err)
				}
			} else {
				if len(result.Destroyed) != 0 {
					t.Fatalf("protected checkout destroyed: %#v", result)
				}
				if content, err := os.ReadFile(filepath.Join(lease.Path, "private.env")); err != nil || string(content) != "synthetic private configuration\n" {
					t.Fatalf("refused checkout changed: %q, %v", content, err)
				}
			}
			if content, err := os.ReadFile(external); err != nil || string(content) != "external data\n" {
				t.Fatalf("external target changed: %q, %v", content, err)
			}
			after, err := exec.Command("git", "-C", repo, "rev-parse", "refs/heads/pablosaez/expired-task").Output()
			if err != nil || !bytes.Equal(head, after) {
				t.Fatalf("branch ref changed: %q -> %q (%v)", head, after, err)
			}
		})
	}
}

func TestDestroyWorktree_ConditionalLeaseRechecksBeforeReservation(t *testing.T) {
	repo, pool := setupRepo(t)
	original, err := AcquireLeaseInfo(repo, pool, 1, nil, "expired-task")
	if err != nil {
		t.Fatal(err)
	}
	oldScan := findProcessesInWorktree
	swapped := false
	var replacement LeaseInfo
	findProcessesInWorktree = func(target string) ([]process.ProcessInfo, error) {
		if target == filepath.Dir(original.Path) && !swapped {
			swapped = true
			if err := ReleaseConditional(pool, original.Path, "", ReleasePreconditions{ExpectedLeaseID: &original.LeaseID}, nil); err != nil {
				t.Fatal(err)
			}
			var err error
			replacement, err = AcquireLeaseInfo(repo, pool, 1, nil, "new-owner")
			if err != nil {
				t.Fatal(err)
			}
			if replacement.Path != original.Path {
				t.Fatalf("fixture did not recycle the same slot: %s", replacement.Path)
			}
			if err := os.WriteFile(filepath.Join(replacement.Path, "new-work"), []byte("keep new acquisition\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return oldScan(target)
	}
	t.Cleanup(func() { findProcessesInWorktree = oldScan })
	result, err := DestroyWorktree(pool, original.Path, DestroyOptions{
		IncludeLeased: true, IncludeUnlanded: true, ExpectedLeaseID: &original.LeaseID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !swapped || len(result.Destroyed) != 0 || len(result.Skipped) != 1 {
		t.Fatalf("stale destruction = %#v; swapped=%v", result, swapped)
	}
	if data, err := os.ReadFile(filepath.Join(replacement.Path, "new-work")); err != nil || string(data) != "keep new acquisition\n" {
		t.Fatalf("new work changed: %q, %v", data, err)
	}
	state, err := ReadState(pool)
	if err != nil || len(state.Worktrees) != 1 || state.Worktrees[0].LeaseID != replacement.LeaseID || state.Worktrees[0].Destroying {
		t.Fatalf("new lease changed: %#v (%v)", state, err)
	}
}

func TestDestroyWorktree_IncludeUnlandedExecutionSkipsOriginFetch(t *testing.T) {
	repo, poolDir := setupRepo(t)
	lease, err := AcquireLeaseInfo(repo, poolDir, 1, nil, "expired-task")
	if err != nil {
		t.Fatal(err)
	}
	fetchMarker := filepath.Join(t.TempDir(), "fetch-ran")
	if runtime.GOOS != "windows" {
		runGit(t, repo, "remote", "set-url", "origin", "ssh://example.invalid/repo.git")
		runGit(t, repo, "config", "core.sshCommand", "touch "+quoteForShell(fetchMarker)+" && exit 1")
	}

	result, err := DestroyWorktree(poolDir, lease.Path, DestroyOptions{
		IncludeLeased:   true,
		IncludeUnlanded: true,
		ExpectedLeaseID: &lease.LeaseID,
	})
	if err != nil {
		t.Fatalf("DestroyWorktree failed: %v", err)
	}
	if len(result.Destroyed) != 1 || len(result.Skipped) != 0 {
		t.Fatalf("expected 1 destroyed worktree, got %#v", result)
	}
	if _, err := os.Stat(lease.Path); !os.IsNotExist(err) {
		t.Fatalf("expected worktree directory removed: %v", err)
	}
	if runtime.GOOS != "windows" {
		if _, err := os.Stat(fetchMarker); !os.IsNotExist(err) {
			t.Fatalf("execution with --include-unlanded must not fetch origin")
		}
	}
}

func TestDestroyWorktree_RetriesTransientProcessSurvivorAndMarksRemovalAttempted(t *testing.T) {
	t.Run("transient survivor clears on retry", func(t *testing.T) {
		repo, poolDir := setupRepo(t)
		lease, err := AcquireLeaseInfo(repo, poolDir, 1, nil, "expired-task")
		if err != nil {
			t.Fatal(err)
		}
		oldFind := findProcessesInWorktree
		oldTerminate := terminateExpiredWorktreeProcesses
		t.Cleanup(func() {
			findProcessesInWorktree = oldFind
			terminateExpiredWorktreeProcesses = oldTerminate
		})
		terminateCalls := 0
		findProcessesInWorktree = func(target string) ([]process.ProcessInfo, error) {
			if target != filepath.Dir(lease.Path) {
				return nil, nil
			}
			// Remain present until the second termination round finishes.
			if terminateCalls < 2 {
				return []process.ProcessInfo{{PID: 999999, Name: "spring-worker"}}, nil
			}
			return nil, nil
		}
		terminateExpiredWorktreeProcesses = func(target string, _ time.Duration) ([]process.ProcessInfo, error) {
			if target == filepath.Dir(lease.Path) {
				terminateCalls++
			}
			return nil, nil
		}

		result, err := DestroyWorktree(poolDir, lease.Path, DestroyOptions{
			IncludeLeased:          true,
			IncludeUnlanded:        true,
			IncludeInUse:           true,
			ExpectedLeaseID:        &lease.LeaseID,
			ExpireAfter:            time.Nanosecond,
			TerminateAgentSessions: true,
		})
		if err != nil || len(result.Destroyed) != 1 || len(result.Skipped) != 0 {
			t.Fatalf("expected destroy to succeed after retry, got result=%#v err=%v", result, err)
		}
		if terminateCalls != 2 {
			t.Fatalf("expected 2 termination rounds, got %d", terminateCalls)
		}
	})

	t.Run("persistent survivor refuses without attempting removal", func(t *testing.T) {
		repo, poolDir := setupRepo(t)
		lease, err := AcquireLeaseInfo(repo, poolDir, 1, nil, "expired-task")
		if err != nil {
			t.Fatal(err)
		}
		oldFind := findProcessesInWorktree
		oldTerminate := terminateExpiredWorktreeProcesses
		t.Cleanup(func() {
			findProcessesInWorktree = oldFind
			terminateExpiredWorktreeProcesses = oldTerminate
		})
		terminateCalls := 0
		findProcessesInWorktree = func(target string) ([]process.ProcessInfo, error) {
			if target == filepath.Dir(lease.Path) {
				return []process.ProcessInfo{{PID: 999999, Name: "stubborn-worker"}}, nil
			}
			return nil, nil
		}
		terminateExpiredWorktreeProcesses = func(target string, _ time.Duration) ([]process.ProcessInfo, error) {
			if target == filepath.Dir(lease.Path) {
				terminateCalls++
			}
			return nil, nil
		}

		result, err := DestroyWorktree(poolDir, lease.Path, DestroyOptions{
			IncludeLeased:          true,
			IncludeUnlanded:        true,
			IncludeInUse:           true,
			ExpectedLeaseID:        &lease.LeaseID,
			ExpireAfter:            time.Nanosecond,
			TerminateAgentSessions: true,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(result.Destroyed) != 0 || len(result.Skipped) != 1 {
			t.Fatalf("expected 1 skip, got %#v", result)
		}
		if result.Skipped[0].RemovalAttempted {
			t.Fatalf("pre-removal survivor skip must keep RemovalAttempted=false: %#v", result.Skipped[0])
		}
		if terminateCalls != destroyTerminationRetries+1 {
			t.Fatalf("expected %d termination attempts, got %d", destroyTerminationRetries+1, terminateCalls)
		}
	})

	t.Run("removal failure marks RemovalAttempted true", func(t *testing.T) {
		repo, poolDir := setupRepo(t)
		lease, err := AcquireLeaseInfo(repo, poolDir, 1, nil, "expired-task")
		if err != nil {
			t.Fatal(err)
		}
		oldRemove := removeManagedWorktreeFunc
		t.Cleanup(func() { removeManagedWorktreeFunc = oldRemove })
		removeManagedWorktreeFunc = func(string, WorktreeEntry) error {
			return os.ErrPermission
		}

		result, err := DestroyWorktree(poolDir, lease.Path, DestroyOptions{
			IncludeLeased:   true,
			IncludeUnlanded: true,
			ExpectedLeaseID: &lease.LeaseID,
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if len(result.Destroyed) != 0 || len(result.Skipped) != 1 {
			t.Fatalf("expected 1 skip, got %#v", result)
		}
		if !result.Skipped[0].RemovalAttempted {
			t.Fatalf("failed removal must set RemovalAttempted=true: %#v", result.Skipped[0])
		}
	})
}
