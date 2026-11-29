package database

import (
	"path/filepath"
	"strings"

	"entgo.io/ent/dialect/sql"
	"github.com/ppxb/miyabi/internal/domain"
	"github.com/ppxb/miyabi/internal/ent/file"
	"github.com/ppxb/miyabi/internal/ent/predicate"
)

// LibraryFiles scopes file rows to the account and root directory of a mounted source.
func LibraryFiles(source domain.LibrarySource) predicate.File {
	return file.And(file.AccountIDEQ(source.AccountID), file.RootIDEQ(source.Directory.ID))
}

// LocalFiles scopes the shared local index to one configured directory.
func LocalFiles(root string) predicate.File {
	root = filepath.Clean(root)
	prefix := root
	if !strings.HasSuffix(prefix, string(filepath.Separator)) {
		prefix += string(filepath.Separator)
	}
	return file.And(file.AccountIDEQ(domain.LocalAccountID), file.Or(
		file.PathEQ(root),
		func(s *sql.Selector) {
			s.Where(sql.ExprP("substr("+s.C(file.FieldPath)+", 1, length(?)) = ?", prefix, prefix))
		},
	))
}
