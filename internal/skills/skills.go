// Package skills charge les skills déclarées par l'utilisateur dans le
// sous-répertoire "skills" du workspace du bot (voir
// internal/config.Config.SkillsDir). Une skill est TOUJOURS un
// sous-répertoire dédié contenant un fichier SKILL.md (jamais un fichier
// Markdown directement dans "skills/") — pratique pour regrouper une skill
// avec d'éventuels fichiers annexes (exemples, scripts...) dans son propre
// répertoire dès le départ, plutôt que de devoir migrer un fichier plat le
// jour où elle en a besoin. Ce fichier a un en-tête optionnel délimité par
// "---" :
//
//	---
//	name: nom-de-la-skill
//	description: ce que fait la skill et quand l'utiliser
//	---
//	Instructions détaillées pour le modèle...
//
// Seuls le nom et la description sont chargés en mémoire au démarrage (et
// injectés dans le prompt système) : le corps n'est lu par le modèle que
// s'il choisit d'appeler read_file sur le chemin de la skill, pour éviter de
// saturer le contexte avec des skills non pertinentes pour la conversation
// en cours.
package skills

import (
	"bufio"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Skill est une skill déclarée par l'utilisateur.
type Skill struct {
	Name        string
	Description string
	Path        string // chemin absolu du fichier Markdown, à lire via read_file pour les instructions complètes
}

// defaultSkillDir est le sous-répertoire de la skill fournie d'office dans
// le workspace (voir EnsureDefaults) : elle explique au modèle lui-même
// comment déclarer de nouvelles skills dans ce même répertoire.
const defaultSkillDir = "creer-une-skill"

const defaultSkillContent = `---
name: creer-une-skill
description: Explains how to declare a new skill in this workspace (format, location, header). Use when asked to create, add or declare a new skill.
---
# Creating a skill

A skill is ALWAYS a dedicated subdirectory of this directory ("skills/")
containing a "SKILL.md" file, with an optional header delimited by "---"
lines:

` + "```" + `
skills/skill-name/SKILL.md
` + "```" + `

` + "```" + `
---
name: skill-name
description: what the skill does and when to use it
---
Detailed instructions for the model: steps to follow, examples,
constraints...
` + "```" + `

The dedicated subdirectory also lets you store, if needed, auxiliary files
(examples, scripts...) next to SKILL.md.

Rules:
- "name" and "description" are loaded when the bot starts and added to the
  system prompt (list of available skills): the description must be short
  and precise, it is what tells you when to read and use the skill.
- The body (after the header) is only read by the model if it calls
  read_file on the given path: the detailed instructions can therefore be as
  long as needed, they do not pollute the context by default.
- Without a header, the subdirectory name is used as the name, and the
  description stays empty — it is always better to fill in both explicitly.
- Always illustrate instructions with concrete examples (an exact command
  rather than a vague description, a before/after excerpt...): a skill that
  only explains in the abstract is harder to apply correctly than one that
  shows. Example below.

To create a new skill, write a file in this format in this directory with
create_file (already accessible without any particular permission, it is
the bot's workspace). A new skill only appears in the list of available
skills after the bot is restarted: loading happens only once, at startup.

## Example: best practices for command calls (run_shell)

Here, as an example of a well-written skill (short instructions, each one
illustrated), are best practices for calling ` + "`run_shell`" + `:

**Always give a concrete example.** Bad: "I will list the recently modified
files." Good:

` + "```" + `
find . -maxdepth 2 -type f -mtime -1
` + "```" + `

**Explore read-only before modifying.** Before a ` + "`mv`" + `, first check what you
are targeting:

` + "```" + `
ls -la old_name.txt
mv old_name.txt new_name.txt
` + "```" + `

**One command at a time, no long chains.** Bad:
` + "`grep -rl TODO . | xargs sed -i '' 's/TODO/FIXME/g' && git diff --stat`" + `
(a link can fail silently). Prefer several short calls, checking each result
before moving on.

**No need for ` + "`cd`" + `.** ` + "`run_shell`" + ` already runs in the current authorized
directory: no need to chain a ` + "`cd`" + ` to the same place. For another directory,
the command will itself ask for access (` + "`request_directory_access`" + `).

**No interactive commands.** ` + "`run_shell`" + ` has no standard input: a command that
waits for confirmation stays blocked until the timeout.
Bad: ` + "`npm init`" + ` (asks questions). Good: ` + "`npm init -y`" + `.

**Check the result before moving on.** Do not assume a command succeeded:
look at the output actually returned before describing the result or running
the next command.

**Some commands are blocked, no point insisting.**
` + "`rm -rf`" + `/` + "`rm -f`" + `, disk formatting, machine shutdown, etc. are refused before
even running (safeguard in the code). If a command comes back with a
"dangerous pattern detected" error, propose an alternative rather than
rewording it to get around the filter.
`

// EnsureDefaults crée, si absents, les sous-répertoires des skills par
// défaut ("creer-une-skill", "configure-mcp") dans dir (voir defaultSkillContent) : le dossier
// "skills/" du workspace contient toujours d'office cette meta-skill
// expliquant comment en déclarer de nouvelles. N'écrase jamais un fichier
// SKILL.md déjà présent à ce chemin (y compris modifié ou vidé par
// l'utilisateur) : seule son absence déclenche la (re)création.
func EnsureDefaults(dir string) error {
	for _, d := range []struct{ name, content string }{
		{defaultSkillDir, defaultSkillContent},
		{configureMCPSkillDir, configureMCPSkillContent},
	} {
		if err := ensureSkill(dir, d.name, d.content); err != nil {
			return err
		}
	}
	return nil
}

func ensureSkill(dir, name, content string) error {
	skillDir := filepath.Join(dir, name)
	path := filepath.Join(skillDir, "SKILL.md")
	if _, err := os.Stat(path); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(content), 0o644)
}

// Load scans dir à la recherche de skills : chaque sous-répertoire immédiat
// contenant un fichier "SKILL.md". Une skill est toujours dans son propre
// sous-répertoire (jamais un fichier Markdown directement dans dir, voir le
// commentaire de package). Un dir absent n'est pas une erreur (aucune skill
// déclarée).
func Load(dir string) ([]Skill, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}

	var out []Skill
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		candidate := filepath.Join(dir, e.Name(), "SKILL.md")
		if _, err := os.Stat(candidate); err != nil {
			continue
		}

		abs, err := filepath.Abs(candidate)
		if err != nil {
			continue
		}
		s, err := parseSkillFile(abs)
		if err != nil {
			continue
		}
		out = append(out, s)
	}

	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// parseSkillFile lit l'en-tête "name"/"description" d'un fichier SKILL.md.
// Le nom du sous-répertoire qui le contient sert de nom par défaut ; à
// défaut d'en-tête, la description reste vide.
func parseSkillFile(path string) (Skill, error) {
	s := Skill{
		Name: filepath.Base(filepath.Dir(path)),
		Path: path,
	}

	f, err := os.Open(path)
	if err != nil {
		return Skill{}, err
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	if !scanner.Scan() || strings.TrimSpace(scanner.Text()) != "---" {
		return s, nil
	}
	for scanner.Scan() {
		line := scanner.Text()
		if strings.TrimSpace(line) == "---" {
			break
		}
		key, value, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		value = strings.Trim(strings.TrimSpace(value), `"'`)
		switch strings.ToLower(key) {
		case "name":
			if value != "" {
				s.Name = value
			}
		case "description":
			s.Description = value
		}
	}
	return s, scanner.Err()
}

// Summary rend un résumé textuel des skills disponibles, destiné à être
// ajouté au prompt système : le modèle y voit le nom, la description et le
// chemin de chaque skill, et peut lire ce chemin via read_file pour obtenir
// les instructions complètes le moment venu. Retourne "" si skills est vide.
func Summary(list []Skill) string {
	if len(list) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("Available skills. As soon as a request matches the description of one of them, your VERY FIRST action must be to read its file (read_file on the given path) — before any other tool, before exploring on your own, before trying a command off the cuff to see if it works. Never attempt the task your own way and fall back on the skill only if that fails: read it first, then apply exactly what it says.\n")
	for _, s := range list {
		if s.Description != "" {
			b.WriteString("- " + s.Name + ": " + s.Description + " [" + s.Path + "]\n")
		} else {
			b.WriteString("- " + s.Name + " [" + s.Path + "]\n")
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// SummaryWithLoad est Summary pour un harnais qui fournit l'outil load_skill :
// le modèle charge une skill par son NOM (pas de chemin à lire).
func SummaryWithLoad(list []Skill) string {
	if len(list) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("Available skills. As soon as a request matches the description of one of them, your VERY FIRST action must be to call load_skill with its name — before any other tool, before exploring on your own. It returns the skill's instructions and a plan validated by a logic engine; then follow that plan. Never attempt the task your own way first.\n")
	for _, s := range list {
		if s.Description != "" {
			b.WriteString("- " + s.Name + ": " + s.Description + "\n")
		} else {
			b.WriteString("- " + s.Name + "\n")
		}
	}
	return strings.TrimRight(b.String(), "\n")
}
