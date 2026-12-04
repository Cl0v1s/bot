package ontology

import "testing"

func TestStripPasted(t *testing.T) {
	in := "avant " + PasteStart + "a\nb\nc Paris" + PasteEnd + " après"
	if got, want := stripPasted(in), "avant   après"; got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}
