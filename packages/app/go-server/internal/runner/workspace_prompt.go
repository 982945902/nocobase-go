package runner

import (
	"fmt"
	"regexp"
	"strings"
)

const notesPlaceholder = "{{runner.workspaceNotes}}"
const initPlaceholder = "{{runner.workspaceInit}}"

var promptBreaks = regexp.MustCompile("\n{3,}")

func (w *workspace) cwd() string {
	if w.primary != "" {
		return w.primary
	}
	if len(w.repos) > 0 {
		return w.repos[0].path
	}
	return w.path
}

func (w *workspace) workspaceNotes(o offer) string {
	lines := make([]string, 0, 14+len(w.repos)+len(w.notes))
	if len(o.Workspace.Dirs) == 0 {
		lines = append(lines, fmt.Sprintf("Your working directory is %s, an empty directory kept for this task; you start in it.", w.path))
	} else {
		lines = append(lines, fmt.Sprintf("You start in %s. The runner keeps this task's own files in %s.", w.cwd(), w.path))
	}
	lines = append(lines, fmt.Sprintf("TMPDIR, TMP and TEMP point to %s, which you and your child processes may write.", w.temp), "All runs of this task share a fixed workspace on this machine, including other agents and read-only runs. Coordinate concurrent changes yourself. Each agent resumes its own session here; old attempt directories and sessions are not migrated.", "This machine can run the Runner and development servers from several tasks at once. Never terminate processes by matching names, patterns, or paths, including with `pkill -f`, `pgrep | kill`, or `killall` targeting `nocobase`, `pnpm dev`, `vite`, or `node`.", "To stop a background service, signal only the exact PID you recorded when you started it, or find the listening PID on your task's dedicated port and verify that its working directory (cwd) belongs to this task before stopping it. The Runner automatically cleans up this run's leftover child processes when it ends.")
	if len(o.Workspace.Dirs) > 0 {
		lines = append(lines, fmt.Sprintf("Keep drafts and temporary tools outside repositories, in the task's temporary directory (%s). The runner preserves code, uncommitted changes, dependencies and build artifacts when a run ends or is interrupted. Commit and push your own work explicitly; the runner never commits or pushes for you. Run-private temporary files are removed.", w.temp), "Working directories (the first is the primary one):")
		index := 0
		for _, item := range o.Workspace.Dirs {
			name := ""
			if item.Name != "" {
				name = " (" + item.Name + ")"
			}
			if item.Kind == "directory" {
				lines = append(lines, fmt.Sprintf("- %s%s: a directory used in place, not a checkout; there is no branch to push, so leave version control to the people who own it.", item.Path, name))
				continue
			}
			repo := w.repos[index]
			index++
			if o.Workspace.ReadOnly {
				lines = append(lines, fmt.Sprintf("- %s%s: %s, branch %s from %s (a shared workspace for a read-only run: change no tracked file, commit and push nothing).", repo.path, name, repo.rawURL, repo.branch, item.DefaultBranch))
			} else {
				lines = append(lines, fmt.Sprintf("- %s%s: %s, starting target branch %s from %s, local branch %s. You may switch or create branches and push any branch of this repository after checking the current branch, with git push origin HEAD:refs/heads/<branch> (requested initial target: %s). Never rewrite already-pushed history or force push. Open and update change requests (pull or merge requests) with the code host's command line, such as gh, glab or gitee, when one is available; %s pr link and pr unlink manage the task's other associations. Check each command's --help for arguments.", repo.path, name, repo.rawURL, repo.branch, item.DefaultBranch, repo.localBranch, repo.branch, o.CLI.Name))
			}
		}
		if o.Workspace.ReadOnly {
			lines = append(lines, "This step only reads: another run may be changing the same branch in this same directory at the same time. Change no tracked file, commit and push nothing; the runner pushes nothing from this checkout. You may still prepare the checkout to run things here: initialize submodules, install dependencies, build, start the application and run checks.")
		}
		for _, repo := range w.repos {
			if repo.initializing {
				lines = append(lines, fmt.Sprintf("The remote %s has no refs. This checkout is initializing it on %s, with no base commit. Implement the task in this directory, verify the result, then commit and push this branch. This first delivery needs no pull request, even if the usual workflow asks for one: there is no base branch yet. The push may only create the branch, not overwrite a branch created by someone else. Preserve existing files and commits on a retry. Report the actual checks and any failure; do not claim the task is complete merely because the first push succeeded.", repo.rawURL, repo.branch))
			}
		}
		lines = append(lines, fmt.Sprintf("Keep every file you write inside these directories or the task's temporary directory (%s).", w.temp))
	}
	if w.skills != "" {
		lines = append(lines, fmt.Sprintf("Your skills are in %s, one directory each with its SKILL.md; read a skill's SKILL.md when its description fits what you are doing.", w.skills))
		if o.Tool.Kind == "claude" {
			lines = append(lines, "With the Skill tool, name a skill with the `nocobase-runner:` prefix, such as `nocobase-runner:<skill name>`.")
		}
	}
	if len(w.notes) > 0 {
		lines = append(lines, "Files the application placed for this run:")
		for _, note := range w.notes {
			lines = append(lines, "- "+note)
		}
	}
	if o.CLI.Name != "" {
		lines = append(lines, fmt.Sprintf("`%s` is on your PATH; run `%s --help` for what it can do.", o.CLI.Name, o.CLI.Name))
	}
	return strings.Join(lines, "\n")
}

func (w *workspace) renderPrompt(o offer) (Prompt, []string) {
	prompt := o.Prompt
	var dirs, parts []string
	if strings.Contains(prompt.System, notesPlaceholder) {
		parts = append(parts, w.workspaceNotes(o))
	}
	if strings.Contains(prompt.System, initPlaceholder) {
		for _, p := range w.pending {
			if p.prompt != "" {
				dirs = append(dirs, p.dir)
				parts = append(parts, "This working directory was just prepared for this task. Before you start working, do the following in "+p.dir+":\n\n"+strings.TrimSpace(p.prompt))
			}
		}
	}
	if prompt.Turn != "" {
		parts = append(parts, prompt.Turn)
	}
	prompt.Turn = strings.Join(parts, "\n\n")
	system := strings.ReplaceAll(strings.ReplaceAll(prompt.System, notesPlaceholder, ""), initPlaceholder, "")
	prompt.System = strings.TrimRight(promptBreaks.ReplaceAllString(system, "\n\n"), " \t\r\n\v\f\u00a0\ufeff\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000")
	return prompt, dirs
}
