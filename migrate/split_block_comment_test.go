package migrate

import (
	"strings"
	"testing"
)

// TestSplitStatements_BlockCommentKeepsTokenBoundary 块注释被剥离时不得把
// 两侧词元粘连：剥离注释必须留下词元边界（等价于空白），否则合法 SQL
// 被改写成非法/另一个词元：
//
//	SELECT/*c*/1                 -> 旧实现 "SELECT1"
//	CREATE TABLE t (id INT/*pk*/PRIMARY KEY) -> 旧实现 "id INTPRIMARY KEY"
func TestSplitStatements_BlockCommentKeepsTokenBoundary(t *testing.T) {
	stmts, err := SplitStatements("SELECT/*c*/1;\nCREATE TABLE t (id INT/*pk*/PRIMARY KEY);\n")
	if err != nil {
		t.Fatalf("SplitStatements: %v", err)
	}
	if len(stmts) != 2 {
		t.Fatalf("got %d statements, want 2: %q", len(stmts), stmts)
	}
	if strings.Contains(stmts[0], "SELECT1") {
		t.Errorf("块注释剥离后词元粘连: %q（应为 SELECT 1）", stmts[0])
	}
	if !strings.Contains(stmts[0], "SELECT 1") {
		t.Errorf("块注释剥离后应保留词元边界: %q", stmts[0])
	}
	if !strings.Contains(stmts[1], "INT PRIMARY KEY") {
		t.Errorf("行内块注释剥离后词元粘连: %q（应为 id INT PRIMARY KEY）", stmts[1])
	}
}
