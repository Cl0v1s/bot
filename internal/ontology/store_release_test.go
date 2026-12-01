package ontology

import (
	"context"
	"testing"
)

type closableEmbedder struct{ closed int }

func (c *closableEmbedder) Embed(ctx context.Context, in []string) ([][]float32, error) {
	return nil, nil
}
func (c *closableEmbedder) Close() error { c.closed++; return nil }

func TestReleaseEmbedder(t *testing.T) {
	e := &closableEmbedder{}
	s := &Store{Embedder: e}
	if err := s.ReleaseEmbedder(); err != nil || e.closed != 1 {
		t.Fatalf("err=%v closed=%d", err, e.closed)
	}
	if err := (&Store{}).ReleaseEmbedder(); err != nil {
		t.Fatal(err)
	}
}
