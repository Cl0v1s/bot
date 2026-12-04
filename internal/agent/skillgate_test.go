package agent

import (
	"testing"

	"bot/internal/llm"
	"bot/internal/skills"
)

func call(name, args string) llm.ToolCall {
	var tc llm.ToolCall
	tc.Function.Name = name
	tc.Function.Arguments = args
	return tc
}

func TestSkillAlreadyRead(t *testing.T) {
	sk := skills.Skill{Name: "web-researcher", Path: "/ws/skills/web-researcher/SKILL.md"}
	if skillAlreadyRead(sk, nil) {
		t.Error("rien lu")
	}
	read := []llm.Message{{ToolCalls: []llm.ToolCall{call("read_file", `{"path":"/ws/skills/web-researcher/SKILL.md"}`)}}}
	if !skillAlreadyRead(sk, read) {
		t.Error("lue par read_file")
	}
	loaded := []llm.Message{{ToolCalls: []llm.ToolCall{call("load_skill", `{"name":"Web-Researcher"}`)}}}
	if !skillAlreadyRead(sk, loaded) {
		t.Error("chargée par load_skill")
	}
}
