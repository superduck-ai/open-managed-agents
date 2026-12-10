package systemprompt

import harness "github.com/superduck-ai/open-managed-agents/internal/cloudharness"

const (
	ExtensionName = "system-prompt"

	PersonaPrefixSectionName = "deployment:persona-prefix"
	PersonaSuffixSectionName = "deployment:persona-suffix"

	OrderPlatform          = 0
	OrderPersonaPrefix     = 500
	OrderEnvironment       = 1000
	OrderPolicy            = 2000
	OrderToolGuidance      = 3000
	OrderAgentInstructions = 5000
	OrderDeliverables      = 8000
	OrderSessionContext    = 9000
	OrderStructuredOutput  = 9500
	OrderPersonaSuffix     = 10000

	ContextOrderWorkingDirectory   = 100
	ContextOrderSandboxPolicy      = 110
	ContextOrderApprovalPolicy     = 115
	ContextOrderSubagentDelegation = 120
	ContextOrderRuntimeMetadata    = 200
)

func DefaultSandboxToolOrder() []string {
	return []string{
		"Bash",
		"Read",
		"Write",
		"Edit",
		"Grep",
		"Glob",
		harness.ToolOrderRest,
	}
}
