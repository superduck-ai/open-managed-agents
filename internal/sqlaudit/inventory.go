package sqlaudit

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/superduck-ai/yourbatis"
	"github.com/superduck-ai/yourbatis/inspect"
)

type InventoryOptions struct {
	DBDir        string
	MapperFilter string
	RepoRoot     string
	ForeachCount int
	MaxVariants  int
}

func BuildInventory(opts InventoryOptions) ([]StatementReport, int, error) {
	mappers, err := inspect.InspectPackage(opts.DBDir)
	if err != nil {
		return nil, 0, fmt.Errorf("inspect package %s: %w", opts.DBDir, err)
	}
	if opts.ForeachCount <= 0 {
		opts.ForeachCount = 2
	}
	if opts.MaxVariants <= 0 {
		opts.MaxVariants = 12
	}

	filter := strings.TrimSpace(opts.MapperFilter)
	var statements []StatementReport
	mapperCount := 0

	for _, pkgMapper := range mappers {
		if filter != "" && !strings.EqualFold(pkgMapper.Mapper.Namespace, filter) && !strings.EqualFold(pkgMapper.InterfaceName, filter) {
			continue
		}
		mapperCount++
		for _, stmt := range pkgMapper.Mapper.Statements {
			sourcePath := formatSourcePath(opts.RepoRoot, stmt.Source.File, stmt.Source.Line)
			var paramTypes map[string]string
			if methodInfo, ok := pkgMapper.Methods[stmt.ID]; ok {
				paramTypes = methodInfo.ParamTypes
			}
			rep := StatementReport{
				Mapper:      pkgMapper.Mapper.Namespace,
				StatementID: stmt.ID,
				Command:     string(stmt.Command),
				ResultMode:  string(stmt.ResultMode),
				Source:      sourcePath,
				Dynamic:     statementHasDynamicNodes(stmt.Body),
			}
			variants, err := inspect.ExpandVariants(stmt, paramTypes, yourbatis.DialectPostgres, inspect.ExpandOptions{
				ForeachCount: opts.ForeachCount,
				MaxVariants:  opts.MaxVariants,
			})
			if err != nil {
				rep.ExpandError = err.Error()
				statements = append(statements, rep)
				continue
			}
			for _, v := range variants {
				args := make([]BoundArgInfo, 0, len(v.Args))
				for _, arg := range v.Args {
					args = append(args, BoundArgInfo{
						Position:  arg.Position,
						Path:      arg.Path,
						GoType:    arg.GoType,
						Sensitive: arg.Sensitive,
					})
				}
				rep.Variants = append(rep.Variants, SQLVariantReport{
					Label:       v.Label,
					SQL:         v.SQL,
					Args:        args,
					HasTextExpr: v.HasTextExpr,
					AST:         AnalyzeSQLAST(v.SQL),
				})
			}
			statements = append(statements, rep)
		}
	}

	return statements, mapperCount, nil
}

func statementHasDynamicNodes(nodes []inspect.Node) bool {
	for _, node := range nodes {
		switch typed := node.(type) {
		case *inspect.If, *inspect.Choose, *inspect.Foreach, *inspect.Bind, *inspect.TextExpression:
			return true
		case *inspect.Trim:
			if statementHasDynamicNodes(typed.Body) {
				return true
			}
		}
	}
	return false
}

func formatSourcePath(repoRoot, file string, line int) string {
	display := file
	if repoRoot != "" {
		if rel, err := filepath.Rel(repoRoot, file); err == nil && !strings.HasPrefix(rel, "..") {
			display = filepath.ToSlash(rel)
		}
	}
	if line > 0 {
		return fmt.Sprintf("%s:%d", display, line)
	}
	return display
}
