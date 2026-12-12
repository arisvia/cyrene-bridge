package panel

import (
	"testing"
)

func TestParsePorcelainV2(t *testing.T) {
	raw := `# branch.oid 1234567890abcdef
# branch.head main
# branch.upstream origin/main
# branch.ab +2 -1
1 M. N... 100644 100644 100644 aaa bbb internal/panel/git.go
1 .M N... 100644 100644 100644 aaa bbb README.md
1 MM N... 100644 100644 100644 aaa bbb go.mod
? untracked.txt
`
	branch, up, ahead, behind, staged, modified, untracked := parsePorcelainV2(raw)
	if branch != "main" || up != "origin/main" || ahead != 2 || behind != 1 {
		t.Fatalf("branch=%q up=%q ahead=%d behind=%d", branch, up, ahead, behind)
	}
	if len(staged) != 2 || len(modified) != 2 || len(untracked) != 1 {
		t.Fatalf("staged=%v modified=%v untracked=%v", staged, modified, untracked)
	}
	if untracked[0] != "untracked.txt" {
		t.Fatalf("untracked[0] = %q", untracked[0])
	}
}
