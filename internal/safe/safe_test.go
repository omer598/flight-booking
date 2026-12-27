package safe

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCallReturnsResult(t *testing.T) {
	want := errors.New("failed")

	require.NoError(t, Call(func() error { return nil }))
	require.Equal(t, want, Call(func() error { return want }))
}

func explode() error {
	var seats map[string]int

	seats["1A"] = 1 //nolint:staticcheck // the panic is the point

	return nil
}

func TestCallTurnsPanicIntoError(t *testing.T) {
	err := Call(explode)
	require.ErrorContains(t, err, "assignment to entry in nil map")
	require.ErrorContains(t, err, "safe.explode", "the stack must show where it happened")
}

func TestGoReportsResultAndPanic(t *testing.T) {
	want := errors.New("failed")

	require.NoError(t, <-Go(func() error { return nil }))
	require.Equal(t, want, <-Go(func() error { return want }))
	require.ErrorContains(t, <-Go(explode), "assignment to entry in nil map")
}

// A bare go statement is a way around the recovery, so only this package has one.
func TestGoroutinesStartHere(t *testing.T) {
	files := token.NewFileSet()
	checked := 0

	require.NoError(t, filepath.WalkDir("../..", func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".go") {
			return err
		}

		file, err := parser.ParseFile(files, path, nil, 0)
		if err != nil {
			return err
		}

		checked++

		if file.Name.Name == "safe" {
			return nil
		}

		ast.Inspect(file, func(node ast.Node) bool {
			if statement, ok := node.(*ast.GoStmt); ok {
				t.Errorf("%s: use safe.Go", files.Position(statement.Pos()))
			}

			return true
		})

		return nil
	}))
	require.Greater(t, checked, 30, "the project was not found")
}
