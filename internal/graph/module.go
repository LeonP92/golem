package graph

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
