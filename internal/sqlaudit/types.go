package sqlaudit

import "time"

type Severity string

const (
	SeverityCritical Severity = "critical"
	SeverityHigh     Severity = "high"
	SeverityMedium   Severity = "medium"
	SeverityLow      Severity = "low"
)

type TableScale string

const (
	ScaleXLarge TableScale = "xlarge"
	ScaleLarge  TableScale = "large"
	ScaleMedium TableScale = "medium"
	ScaleSmall  TableScale = "small"
)

type BoundArgInfo struct {
	Position  int    `json:"position"`
	Path      string `json:"path"`
	GoType    string `json:"go_type,omitempty"`
	Sensitive bool   `json:"sensitive,omitempty"`
}

type ASTSummary struct {
	Parsed          bool     `json:"parsed"`
	ParseError      string   `json:"parse_error,omitempty"`
	StatementKind   string   `json:"statement_kind,omitempty"`
	HasWriteCTE     bool     `json:"has_write_cte,omitempty"`
	Tables          []string `json:"tables,omitempty"`
	WhereColumns    []string `json:"where_columns,omitempty"`
	JoinColumns     []string `json:"join_columns,omitempty"`
	OrderByColumns  []string `json:"order_by_columns,omitempty"`
	FunctionWrapped []string `json:"function_wrapped_columns,omitempty"`
	CalledFunctions []string `json:"called_functions,omitempty"`
	HasLimit        bool     `json:"has_limit,omitempty"`
	HasOffset       bool     `json:"has_offset,omitempty"`
	HasJSONFilter   bool     `json:"has_json_filter,omitempty"`
}

type PlanNode struct {
	NodeType       string     `json:"Node Type"`
	RelationName   string     `json:"Relation Name,omitempty"`
	Schema         string     `json:"Schema,omitempty"`
	Alias          string     `json:"Alias,omitempty"`
	IndexName      string     `json:"Index Name,omitempty"`
	StartupCost    float64    `json:"Startup Cost"`
	TotalCost      float64    `json:"Total Cost"`
	PlanRows       float64    `json:"Plan Rows"`
	PlanWidth      int        `json:"Plan Width"`
	IndexCond      string     `json:"Index Cond,omitempty"`
	Filter         string     `json:"Filter,omitempty"`
	RecheckCond    string     `json:"Recheck Cond,omitempty"`
	JoinFilter     string     `json:"Join Filter,omitempty"`
	HashCond       string     `json:"Hash Cond,omitempty"`
	SortKey        []string   `json:"Sort Key,omitempty"`
	SubplanName    string     `json:"Subplan Name,omitempty"`
	ParentRelation string     `json:"Parent Relationship,omitempty"`
	Plans          []PlanNode `json:"Plans,omitempty"`
}

type ExplainResult struct {
	Executed     bool      `json:"executed"`
	Mode         string    `json:"mode,omitempty"`
	Error        string    `json:"error,omitempty"`
	TotalCost    float64   `json:"total_cost,omitempty"`
	PlanRows     float64   `json:"plan_rows,omitempty"`
	RootNodeType string    `json:"root_node_type,omitempty"`
	SeqScans     []string  `json:"seq_scans,omitempty"`
	IndexScans   []string  `json:"index_scans,omitempty"`
	SortNodes    int       `json:"sort_nodes,omitempty"`
	NestedLoops  int       `json:"nested_loops,omitempty"`
	Plan         *PlanNode `json:"plan,omitempty"`
}

type Finding struct {
	Severity       Severity `json:"severity"`
	Rule           string   `json:"rule"`
	Mapper         string   `json:"mapper,omitempty"`
	StatementID    string   `json:"statement_id,omitempty"`
	Variant        string   `json:"variant,omitempty"`
	Source         string   `json:"source,omitempty"`
	Table          string   `json:"table,omitempty"`
	Index          string   `json:"index,omitempty"`
	TotalCost      float64  `json:"total_cost,omitempty"`
	Message        string   `json:"message"`
	Recommendation string   `json:"recommendation,omitempty"`
}

type SQLVariantReport struct {
	Label       string         `json:"label"`
	SQL         string         `json:"sql"`
	Args        []BoundArgInfo `json:"args,omitempty"`
	HasTextExpr bool           `json:"has_text_expr,omitempty"`
	AST         ASTSummary     `json:"ast"`
	Explain     *ExplainResult `json:"explain,omitempty"`
	Findings    []Finding      `json:"findings,omitempty"`
}

type StatementReport struct {
	Mapper      string             `json:"mapper"`
	StatementID string             `json:"statement_id"`
	Command     string             `json:"command"`
	ResultMode  string             `json:"result_mode,omitempty"`
	Source      string             `json:"source"`
	Dynamic     bool               `json:"dynamic"`
	Variants    []SQLVariantReport `json:"variants"`
	ExpandError string             `json:"expand_error,omitempty"`
}

type ColumnInfo struct {
	Name     string `json:"name"`
	DataType string `json:"data_type"`
	NotNull  bool   `json:"not_null"`
}

type IndexInfo struct {
	TableName  string   `json:"table_name"`
	IndexName  string   `json:"index_name"`
	AccessType string   `json:"access_type"`
	IsUnique   bool     `json:"is_unique"`
	IsPrimary  bool     `json:"is_primary"`
	IsValid    bool     `json:"is_valid"`
	IsPartial  bool     `json:"is_partial"`
	Predicate  string   `json:"predicate,omitempty"`
	KeyColumns []string `json:"key_columns"`
	Include    []string `json:"include,omitempty"`
	Definition string   `json:"definition"`
}

type ForeignKeyInfo struct {
	ConstraintName string   `json:"constraint_name"`
	TableName      string   `json:"table_name"`
	Columns        []string `json:"columns"`
	RefTableName   string   `json:"ref_table_name"`
	RefColumns     []string `json:"ref_columns"`
}

type RoutineInfo struct {
	Name       string `json:"name"`
	Language   string `json:"language"`
	Volatility string `json:"volatility"`
	HasQuery   bool   `json:"has_query"`
	Definition string `json:"definition,omitempty"`
}

type TableInfo struct {
	Name        string                `json:"name"`
	Scale       TableScale            `json:"scale"`
	RelTuples   int64                 `json:"rel_tuples"`
	RelPages    int64                 `json:"rel_pages"`
	Columns     map[string]ColumnInfo `json:"columns"`
	Indexes     []IndexInfo           `json:"indexes"`
	ForeignKeys []ForeignKeyInfo      `json:"foreign_keys,omitempty"`
}

type SchemaCatalog struct {
	Tables   map[string]*TableInfo  `json:"tables"`
	Routines map[string]RoutineInfo `json:"routines"`
}

type AuditSummary struct {
	GeneratedAt       time.Time `json:"generated_at"`
	MapperFiles       int       `json:"mapper_files"`
	StatementsTotal   int       `json:"statements_total"`
	DynamicStatements int       `json:"dynamic_statements"`
	VariantsTotal     int       `json:"variants_total"`
	ASTParsed         int       `json:"ast_parsed"`
	ASTFailed         int       `json:"ast_failed"`
	ExplainSucceeded  int       `json:"explain_succeeded"`
	ExplainFailed     int       `json:"explain_failed"`
	TablesTotal       int       `json:"tables_total"`
	IndexesTotal      int       `json:"indexes_total"`
	CriticalCount     int       `json:"critical_count"`
	HighCount         int       `json:"high_count"`
	MediumCount       int       `json:"medium_count"`
	LowCount          int       `json:"low_count"`
}

type AuditReport struct {
	Summary        AuditSummary      `json:"summary"`
	SchemaFindings []Finding         `json:"schema_findings"`
	SQLFindings    []Finding         `json:"sql_findings"`
	Statements     []StatementReport `json:"statements"`
	Uncovered      []UncoveredItem   `json:"uncovered"`
}

type UncoveredItem struct {
	Mapper      string `json:"mapper"`
	StatementID string `json:"statement_id"`
	Variant     string `json:"variant,omitempty"`
	Source      string `json:"source"`
	Stage       string `json:"stage"`
	Reason      string `json:"reason"`
}
