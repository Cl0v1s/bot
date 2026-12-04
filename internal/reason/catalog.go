package reason

import (
	"regexp"
	"sort"
	"strings"

	"bot/internal/skills"
)

// Les outils NATIFS sont décrits en Datalog (kb/capabilities.edn). Ce fichier
// ne gère que ce qui n'y figure pas : les capacités connues à l'exécution
// (serveurs MCP, skills, outils inconnus du catalogue), qui sont ajoutées à
// la base sous la même forme de faits.

// ToolSpec : un outil tel que le registre le déclare au LLM.
type ToolSpec struct {
	Name        string
	Description string
	Params      []string // noms des paramètres de l'outil (schéma JSON), pour extraire les arguments d'une skill
}

// capability : un outil proposé au modèle (natif, groupe MCP, skill).
type capability struct {
	Name string // nom d'outil, "mcp_<serveur>_*" ou "skill:<nom>"
	Kind string // "builtin", "mcp", "skill", "tool"
	Desc string
	Path string // skills : fichier SKILL.md à lire avec read_file
	// Dynamic : absent de kb/capabilities.edn, donc décrit par les champs
	// suivants (écrits dans la base à la place de l'entrée du catalogue).
	Dynamic  bool
	Cost     int64
	Risk     string
	Provides []string
	Needs    []string
	Aliases  []string
}

// replyTool : la capacité « répondre directement » (voir kb/capabilities.edn).
const replyTool = "reply"

var mcpDesc = regexp.MustCompile(`^\[serveur MCP "([^"]+)"\]`)

// mcpServer extrait le nom du serveur d'un outil MCP (nommé
// "mcp_<serveur>_<outil>", voir tools.MCPTool), "" si ce n'en est pas un.
func mcpServer(t ToolSpec) string {
	if m := mcpDesc.FindStringSubmatch(t.Description); m != nil {
		return m[1]
	}
	return ""
}

// buildCapabilities regroupe outils, serveurs MCP et skills en capacités.
// Les outils d'un même serveur MCP forment UNE capacité (« mcp_slack_* ») :
// choisir arbitrairement l'un d'eux n'aurait aucun sens dans un plan. Un
// outil absent du catalogue reçoit une spécification générique : il fournit
// « son propre résultat », visé quand sa description recoupe la demande.
func buildCapabilities(tools []ToolSpec, sk []skills.Skill) []capability {
	known := catalogNames()
	var out []capability
	servers := map[string][]string{}
	for _, t := range tools {
		if t.Name == replyTool {
			continue // pseudo-outil : ajouté plus bas, toujours disponible
		}
		if srv := mcpServer(t); srv != "" {
			servers[srv] = append(servers[srv], t.Name)
			continue
		}
		c := capability{Name: t.Name, Kind: "builtin", Desc: firstLine(t.Description)}
		if !known[t.Name] {
			c.Kind, c.Dynamic, c.Cost, c.Risk, c.Provides = "tool", true, 3, "exec", []string{"tool:" + t.Name}
		}
		out = append(out, c)
	}
	out = append(out, capability{Name: replyTool, Kind: "reply", Desc: "répondre directement dans la conversation (REPL ou mail), sans fichier"})
	names := make([]string, 0, len(servers))
	for s := range servers {
		names = append(names, s)
	}
	sort.Strings(names)
	for _, srv := range names {
		toolNames := servers[srv]
		sort.Strings(toolNames)
		out = append(out, capability{
			Name: "mcp_" + srv + "_*", Kind: "mcp", Dynamic: true,
			Desc: "outils du serveur MCP " + srv + " (" + strings.Join(toolNames, ", ") + ")",
			Cost: 3, Risk: "net", Provides: []string{"external:" + srv}, Aliases: []string{fold(srv)},
		})
	}
	// Avec l'outil load_skill, une skill se charge par son nom ; sans lui,
	// repli sur la lecture du fichier (Path).
	loader := false
	for _, t := range tools {
		if t.Name == "load_skill" {
			loader = true
		}
	}
	for _, s := range sk {
		path := s.Path
		if loader {
			path = ""
		}
		out = append(out, capability{
			Name: "skill:" + s.Name, Kind: "skill", Dynamic: true, Desc: s.Description, Path: path,
			Cost: 0, Risk: "read", Provides: []string{"skill:" + s.Name}, Aliases: []string{fold(s.Name)},
		})
	}
	return out
}

// dynamicLabel : libellé d'un état dynamique (skill:x, external:x, tool:x).
func dynamicLabel(state string) string {
	switch {
	case strings.HasPrefix(state, "skill:"):
		return "instructions de la skill " + strings.TrimPrefix(state, "skill:")
	case strings.HasPrefix(state, "external:"):
		return "données du service " + strings.TrimPrefix(state, "external:")
	case strings.HasPrefix(state, "tool:"):
		return "résultat de l'outil " + strings.TrimPrefix(state, "tool:")
	}
	return state
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	r := []rune(s)
	if len(r) > 160 {
		s = string(r[:160]) + "…"
	}
	return s
}
