package lineage

import (
	"testing"
)

func TestRecordChainUsesEveryByteAndCompleteRecords(t *testing.T) {
	base := EmptyHead()
	first, err := Advance(base, []string{"{\"text\":\"hello\"}\n"})
	if err != nil {
		t.Fatal(err)
	}
	second, _ := Advance(base, []string{"{\"text\":\"world\"}\n"})
	if first == second || first.Records != 1 {
		t.Fatal("record content not chained")
	}
	for _, line := range []string{"{}", "{}\n{}\n", "\xff\n", "not-json\n", "\n"} {
		if _, err := Advance(base, []string{line}); err == nil {
			t.Errorf("accepted incomplete/invalid record %q", line)
		}
	}
	all, _ := Advance(base, []string{"{}\n", "[]\n"})
	one, _ := Advance(base, []string{"{}\n"})
	split, _ := Advance(one, []string{"[]\n"})
	if all != split {
		t.Fatal("batch boundaries changed the chain")
	}
}
