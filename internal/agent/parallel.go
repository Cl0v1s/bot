package agent

import (
	"context"
	"encoding/json"

	"bot/internal/llm"
	"bot/internal/tools"
)

// maxParallelFetches : onglets chargés en même temps au plus.
const maxParallelFetches = 4

type toolFuture struct {
	done   chan struct{}
	result string
	err    error
}

// parallelSafe : appels sans effet de bord ni demande de permission, qui
// peuvent s'exécuter en même temps (save_to écrit un fichier : exclu).
func parallelSafe(name, args string) bool {
	var a struct {
		SaveTo string `json:"save_to"`
	}
	return name == "browser_fetch" && json.Unmarshal([]byte(args), &a) == nil && a.SaveTo == ""
}

// startParallelCalls lance ensemble les appels consécutifs parallélisables à
// partir de calls[from] (s'il y en a au moins deux) et les inscrit dans
// futures, indexés comme calls. Des appels identiques partagent un résultat.
// Les autres outils restent exécutés à leur tour, dans l'ordre demandé.
func startParallelCalls(ctx context.Context, registry *tools.Registry, calls []llm.ToolCall, from int, futures map[int]*toolFuture) {
	end := from
	for end < len(calls) && parallelSafe(calls[end].Function.Name, calls[end].Function.Arguments) {
		end++
	}
	if end-from < 2 {
		return
	}
	slots := make(chan struct{}, maxParallelFetches)
	byArgs := map[string]*toolFuture{}
	for i := from; i < end; i++ {
		name, args := calls[i].Function.Name, calls[i].Function.Arguments
		if f := byArgs[args]; f != nil {
			futures[i] = f
			continue
		}
		f := &toolFuture{done: make(chan struct{})}
		byArgs[args], futures[i] = f, f
		go func() {
			defer close(f.done)
			slots <- struct{}{}
			defer func() { <-slots }()
			f.result, f.err = registry.Call(ctx, name, args)
		}()
	}
}
