package graph

// Decision: StartLine/EndLine are 1-based inclusive AST ranges, or zero for
// legacy records; hints for the indexed revision, not semantic slices.
type ExportedFunc struct {
	Name      string `json:"name"`
	StartLine int    `json:"start_line,omitempty"`
	EndLine   int    `json:"end_line,omitempty"`
	File      string `json:"file,omitempty"`
	Signature string `json:"signature,omitempty"`
	Doc       string `json:"doc,omitempty"`
}

type ExportedType struct {
	Name      string   `json:"name"`
	StartLine int      `json:"start_line,omitempty"`
	EndLine   int      `json:"end_line,omitempty"`
	File      string   `json:"file,omitempty"`
	Doc       string   `json:"doc,omitempty"`
	Fields    []string `json:"fields,omitempty"`
}

// Decision: every field except Subsystem comes from tree-sitter extraction,
// no LLM per module. Summary is only read from indexes written before
// extraction replaced per-module LLM prose. ExportFns/ExportTypes mirror the
// names for readers that only need names (graphdeps, whoimports).
type ModuleGraph struct {
	Module     string   `json:"module"`
	Summary    string   `json:"summary,omitempty"`
	PackageDoc string   `json:"package_doc,omitempty"`
	Subsystem  string   `json:"subsystem,omitempty"`
	Imports    []string `json:"imports,omitempty"`
	Consts     []string `json:"consts,omitempty"`

	ExportedFuncs []ExportedFunc `json:"exported_funcs,omitempty"`
	ExportedTypes []ExportedType `json:"exported_types,omitempty"`

	ExportFns   []string `json:"export_fns,omitempty"`
	ExportTypes []string `json:"export_types,omitempty"`
}

func (g ModuleGraph) summary() string {
	if g.PackageDoc != "" {
		return g.PackageDoc
	}
	return g.Summary
}
