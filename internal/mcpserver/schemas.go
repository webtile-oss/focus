package mcpserver

// diagnosticsInputSchema is the strict JSON Schema for diagnostics.
const diagnosticsInputSchema = `{
  "type": "object",
  "additionalProperties": false,
  "properties": {
    "workspace": {
      "type": "string",
      "description": "Workspace root directory. Optional; defaults to the active workspace or inferred file root."
    },
    "files": {
      "type": "array",
      "items": { "type": "string" },
      "maxItems": 500,
      "description": "Files to check (workspace-relative or absolute). Omit to inspect open or workspace files."
    },
    "mode": {
      "type": "string",
      "enum": ["delta", "all"],
      "description": "delta filters out pre-existing baseline diagnostics when a baseline exists (default); all returns every matching diagnostic."
    },
    "captureBaseline": {
      "type": "boolean",
      "default": false,
      "description": "When true, records the current diagnostics as the workspace baseline for subsequent delta checks."
    },
    "includeWarnings": {
      "type": "boolean",
      "default": false,
      "description": "Include warning-severity diagnostics in addition to errors."
    },
    "timeoutMs": {
      "type": "integer",
      "minimum": 500,
      "maximum": 120000,
      "default": 5000,
      "description": "Maximum milliseconds to wait for language servers to settle before returning status='unknown'."
    },
    "maxDiagnostics": {
      "type": "integer",
      "minimum": 1,
      "maximum": 500,
      "default": 50,
      "description": "Maximum number of diagnostics to return before truncating."
    }
  }
}`

// definitionInputSchema is the strict JSON Schema for definition.
const definitionInputSchema = `{
  "type": "object",
  "additionalProperties": false,
  "required": ["file", "line"],
  "properties": {
    "workspace": {
      "type": "string",
      "description": "Workspace root directory. Optional when file is inside the workspace."
    },
    "file": {
      "type": "string",
      "description": "Path to the source file containing the symbol."
    },
    "line": {
      "type": "integer",
      "minimum": 1,
      "maximum": 10000000,
      "description": "1-based line number of the symbol."
    },
    "symbol": {
      "type": "string",
      "description": "Symbol identifier on the target line. Required unless column is provided."
    },
    "column": {
      "type": "integer",
      "minimum": 1,
      "maximum": 100000,
      "description": "Optional 1-based column override when multiple occurrences exist on the same line."
    },
    "contextLines": {
      "type": "integer",
      "minimum": 0,
      "maximum": 20,
      "default": 2,
      "description": "Inline source context radius (±N lines) included with each hit."
    },
    "timeoutMs": {
      "type": "integer",
      "minimum": 500,
      "maximum": 120000,
      "default": 10000,
      "description": "Maximum milliseconds to wait for the language server response."
    }
  }
}`

// referencesInputSchema is the strict JSON Schema for references.
const referencesInputSchema = `{
  "type": "object",
  "additionalProperties": false,
  "required": ["file", "line"],
  "properties": {
    "workspace": {
      "type": "string",
      "description": "Workspace root directory. Optional when file is inside the workspace."
    },
    "file": {
      "type": "string",
      "description": "Path to the source file containing the symbol."
    },
    "line": {
      "type": "integer",
      "minimum": 1,
      "maximum": 10000000,
      "description": "1-based line number of the symbol."
    },
    "symbol": {
      "type": "string",
      "description": "Symbol identifier on the target line. Required unless column is provided."
    },
    "column": {
      "type": "integer",
      "minimum": 1,
      "maximum": 100000,
      "description": "Optional 1-based column override when multiple occurrences exist on the same line."
    },
    "includeDeclaration": {
      "type": "boolean",
      "default": false,
      "description": "Include the symbol's own declaration in the returned references."
    },
    "maxResults": {
      "type": "integer",
      "minimum": 1,
      "maximum": 500,
      "default": 50,
      "description": "Maximum number of reference hits to return."
    },
    "contextLines": {
      "type": "integer",
      "minimum": 0,
      "maximum": 20,
      "default": 2,
      "description": "Inline source context radius (±N lines) included with each hit."
    },
    "timeoutMs": {
      "type": "integer",
      "minimum": 500,
      "maximum": 120000,
      "default": 10000,
      "description": "Maximum milliseconds to wait for the language server response."
    }
  }
}`

// hoverInputSchema is the strict JSON Schema for hover.
const hoverInputSchema = `{
  "type": "object",
  "additionalProperties": false,
  "required": ["file", "line"],
  "properties": {
    "workspace": {
      "type": "string",
      "description": "Workspace root directory. Optional when file is inside the workspace."
    },
    "file": {
      "type": "string",
      "description": "Path to the source file containing the symbol."
    },
    "line": {
      "type": "integer",
      "minimum": 1,
      "maximum": 10000000,
      "description": "1-based line number of the symbol."
    },
    "symbol": {
      "type": "string",
      "description": "Symbol identifier on the target line. Required unless column is provided."
    },
    "column": {
      "type": "integer",
      "minimum": 1,
      "maximum": 100000,
      "description": "Optional 1-based column override when multiple occurrences exist on the same line."
    },
    "timeoutMs": {
      "type": "integer",
      "minimum": 500,
      "maximum": 120000,
      "default": 10000,
      "description": "Maximum milliseconds to wait for the language server response."
    }
  }
}`

// symbolsInputSchema is the strict JSON Schema for symbols.
const symbolsInputSchema = `{
  "type": "object",
  "additionalProperties": false,
  "properties": {
    "workspace": {
      "type": "string",
      "description": "Workspace root directory. Optional; defaults to the active workspace or inferred file root."
    },
    "file": {
      "type": "string",
      "description": "Path to a source file for document outline mode. Mutually exclusive with query."
    },
    "query": {
      "type": "string",
      "description": "Symbol query for workspace search (hybrid LSP + identifier-split BM25). Mutually exclusive with file."
    },
    "maxResults": {
      "type": "integer",
      "minimum": 1,
      "maximum": 500,
      "default": 50,
      "description": "Maximum number of symbols to return."
    },
    "contextLines": {
      "type": "integer",
      "minimum": 0,
      "maximum": 20,
      "default": 0,
      "description": "Optional inline source context radius (±N lines) around each symbol."
    },
    "timeoutMs": {
      "type": "integer",
      "minimum": 500,
      "maximum": 120000,
      "default": 10000,
      "description": "Maximum milliseconds to wait for the language server response."
    }
  }
}`

// workspaceStatusInputSchema is the strict JSON Schema for workspace_status.
const workspaceStatusInputSchema = `{
  "type": "object",
  "additionalProperties": false,
  "properties": {
    "workspace": {
      "type": "string",
      "description": "Workspace root directory to inspect. Optional; defaults to the active workspace."
    }
  }
}`
