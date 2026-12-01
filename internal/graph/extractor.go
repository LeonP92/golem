package graph

import (
	"fmt"
	"go/token"
	"strings"
	"unsafe"

	sitter "github.com/tree-sitter/go-tree-sitter"
	golang "github.com/tree-sitter/tree-sitter-go/bindings/go"
	java "github.com/tree-sitter/tree-sitter-java/bindings/go"
	javascript "github.com/tree-sitter/tree-sitter-javascript/bindings/go"
	python "github.com/tree-sitter/tree-sitter-python/bindings/go"
	ruby "github.com/tree-sitter/tree-sitter-ruby/bindings/go"
	rust "github.com/tree-sitter/tree-sitter-rust/bindings/go"
	typescript "github.com/tree-sitter/tree-sitter-typescript/bindings/go"
)

// Decision: ExportFns and ExportTypes remain as name-only slices for backward
// compatibility; richer records are in ExportedFuncs and ExportedTypes.
type StructuralData struct {
	PackageDoc    string
	Imports       []string
	Consts        []string
	ExportFns     []string
	ExportTypes   []string
	ExportedFuncs []ExportedFunc
	ExportedTypes []ExportedType
}

var extToLang = map[string]string{
	".go":   "golang",
	".py":   "python",
	".ts":   "typescript",
	".tsx":  "tsx",
	".js":   "javascript",
	".jsx":  "javascript",
	".mjs":  "javascript",
	".rs":   "rust",
	".java": "java",
	".rb":   "ruby",
}

func LangForExt(ext string) string {
	return extToLang[ext]
}

type langSpec struct {
	grammar func() unsafe.Pointer
	extract func(source []byte, root *sitter.Node) *StructuralData
}

var languages = map[string]langSpec{
	"golang":     {golang.Language, extractGo},
	"python":     {python.Language, extractPython},
	"typescript": {typescript.LanguageTypescript, extractJSTS},
	"tsx":        {typescript.LanguageTSX, extractJSTS},
	"javascript": {javascript.Language, extractJSTS},
	"rust":       {rust.Language, extractRust},
	"java":       {java.Language, extractJava},
	"ruby":       {ruby.Language, extractRuby},
}

func Extract(source []byte, langName string) (*StructuralData, error) {
	spec, ok := languages[langName]
	if !ok {
		return &StructuralData{}, nil
	}

	parser := sitter.NewParser()
	defer parser.Close()
	if err := parser.SetLanguage(sitter.NewLanguage(spec.grammar())); err != nil {
		return nil, err
	}
	tree := parser.Parse(source, nil)
	if tree == nil {
		return nil, fmt.Errorf("graph: parsing %s source failed", langName)
	}
	defer tree.Close()

	d := spec.extract(source, tree.RootNode())
	for _, f := range d.ExportedFuncs {
		d.ExportFns = append(d.ExportFns, f.Name)
	}
	for _, t := range d.ExportedTypes {
		d.ExportTypes = append(d.ExportTypes, t.Name)
	}
	return d, nil
}

func ExtractFile(source []byte, langName, relPath string) (*StructuralData, error) {
	d, err := Extract(source, langName)
	if err != nil {
		return nil, err
	}
	for i := range d.ExportedFuncs {
		d.ExportedFuncs[i].File = relPath
	}
	for i := range d.ExportedTypes {
		d.ExportedTypes[i].File = relPath
	}
	return d, nil
}

func nodeText(source []byte, n *sitter.Node) string {
	return string(source[n.StartByte():n.EndByte()])
}

func collapse(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

func fieldText(source []byte, n *sitter.Node, field string) string {
	f := n.ChildByFieldName(field)
	if f == nil {
		return ""
	}
	return collapse(nodeText(source, f))
}

func childrenByField(n *sitter.Node, field string) []sitter.Node {
	cursor := n.Walk()
	defer cursor.Close()
	return n.ChildrenByFieldName(field, cursor)
}

func signatureBefore(source []byte, from, body *sitter.Node) string {
	end := from.EndByte()
	if body != nil {
		end = body.StartByte()
	}
	return collapse(string(source[from.StartByte():end]))
}

type docStyle struct {
	line func(kind, text string) (doc string, ok bool)
	skip func(kind string) bool
}

// Decision: collectDocAbove walks previous siblings of node and returns the joined
// doc-comment text. Comments are only associated when line-adjacent to the
// declaration (no blank line between). Returns "" if none.
func collectDocAbove(source []byte, node *sitter.Node, st docStyle) string {
	var lines []string
	lastStartRow := node.StartPosition().Row
	for prev := node.PrevSibling(); prev != nil; prev = prev.PrevSibling() {
		if prev.EndPosition().Row+1 < lastStartRow {
			break
		}
		lastStartRow = prev.StartPosition().Row
		if st.skip != nil && st.skip(prev.Kind()) {
			continue
		}
		doc, ok := st.line(prev.Kind(), nodeText(source, prev))
		if !ok {
			break
		}
		lines = append([]string{doc}, lines...)
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}

var goDoc = docStyle{line: func(kind, text string) (string, bool) {
	return stripGoComment(text), kind == "comment"
}}

func stripGoComment(s string) string {
	s = strings.TrimSpace(s)
	if strings.HasPrefix(s, "//") {
		return strings.TrimSpace(strings.TrimPrefix(s, "//"))
	}
	if strings.HasPrefix(s, "/*") && strings.HasSuffix(s, "*/") {
		return strings.TrimSpace(s[2 : len(s)-2])
	}
	return s
}

func extractGo(source []byte, root *sitter.Node) *StructuralData {
	d := &StructuralData{}
	for i := uint(0); i < root.NamedChildCount(); i++ {
		c := root.NamedChild(i)
		switch c.Kind() {
		case "package_clause":
			d.PackageDoc = collectDocAbove(source, c, goDoc)
		case "import_declaration":
			extractGoImports(source, c, d)
		case "function_declaration", "method_declaration":
			extractGoFunc(source, c, d)
		case "type_declaration":
			extractGoTypes(source, c, d)
		case "const_declaration":
			extractGoConsts(source, c, d)
		}
	}
	return d
}

func extractGoImports(source []byte, decl *sitter.Node, d *StructuralData) {
	for i := uint(0); i < decl.NamedChildCount(); i++ {
		child := decl.NamedChild(i)
		switch child.Kind() {
		case "import_spec":
			addGoImport(source, child, d)
		case "import_spec_list":
			for j := uint(0); j < child.NamedChildCount(); j++ {
				if spec := child.NamedChild(j); spec.Kind() == "import_spec" {
					addGoImport(source, spec, d)
				}
			}
		}
	}
}

func addGoImport(source []byte, spec *sitter.Node, d *StructuralData) {
	if text := strings.Trim(fieldText(source, spec, "path"), "\"`"); text != "" {
		d.Imports = append(d.Imports, text)
	}
}

func extractGoFunc(source []byte, decl *sitter.Node, d *StructuralData) {
	nm := fieldText(source, decl, "name")
	if !token.IsExported(nm) {
		return
	}
	d.ExportedFuncs = append(d.ExportedFuncs, ExportedFunc{
		Name:      nm,
		StartLine: sourceStartLine(decl), EndLine: sourceEndLine(decl),
		Signature: signatureBefore(source, decl, decl.ChildByFieldName("body")),
		Doc:       collectDocAbove(source, decl, goDoc),
	})
}

func goSpecs(decl *sitter.Node, kind string) []*sitter.Node {
	var specs []*sitter.Node
	for i := uint(0); i < decl.NamedChildCount(); i++ {
		c := decl.NamedChild(i)
		switch c.Kind() {
		case kind:
			specs = append(specs, c)
		case kind + "_list": // Decision: newer grammars wrap groups in a list node
			for j := uint(0); j < c.NamedChildCount(); j++ {
				if s := c.NamedChild(j); s.Kind() == kind {
					specs = append(specs, s)
				}
			}
		}
	}
	return specs
}

func extractGoTypes(source []byte, decl *sitter.Node, d *StructuralData) {
	specs := goSpecs(decl, "type_spec")
	for _, spec := range specs {
		nm := fieldText(source, spec, "name")
		if !token.IsExported(nm) {
			continue
		}
		// Decision: Each grouped spec carries its own doc; the declaration's doc only
		// applies when it documents a single spec.
		doc := collectDocAbove(source, spec, goDoc)
		if doc == "" && len(specs) == 1 {
			doc = collectDocAbove(source, decl, goDoc)
		}
		d.ExportedTypes = append(d.ExportedTypes, ExportedType{
			Name:      nm,
			StartLine: sourceStartLine(spec), EndLine: sourceEndLine(spec),
			Doc:    doc,
			Fields: extractGoTypeMembers(source, spec.ChildByFieldName("type")),
		})
	}
}

func extractGoTypeMembers(source []byte, typeNode *sitter.Node) []string {
	if typeNode == nil {
		return nil
	}
	var out []string
	switch typeNode.Kind() {
	case "struct_type":
		for i := uint(0); i < typeNode.NamedChildCount(); i++ {
			list := typeNode.NamedChild(i)
			if list.Kind() != "field_declaration_list" {
				continue
			}
			for j := uint(0); j < list.NamedChildCount(); j++ {
				if fd := list.NamedChild(j); fd.Kind() == "field_declaration" {
					if f := goExportedField(source, fd); f != "" {
						out = append(out, f)
					}
				}
			}
		}
	case "interface_type":
		for i := uint(0); i < typeNode.NamedChildCount(); i++ {
			m := typeNode.NamedChild(i)
			switch m.Kind() {
			case "method_elem":
				if token.IsExported(fieldText(source, m, "name")) {
					out = append(out, collapse(nodeText(source, m)))
				}
			case "type_elem":
				if text := collapse(nodeText(source, m)); token.IsExported(goEmbeddedName(text)) {
					out = append(out, text)
				}
			}
		}
	}
	return out
}

func goExportedField(source []byte, fd *sitter.Node) string {
	names := childrenByField(fd, "name")
	if len(names) == 0 {
		text := collapse(nodeText(source, fd))
		if token.IsExported(goEmbeddedName(text)) {
			return text
		}
		return ""
	}
	var keep []string
	for i := range names {
		if nm := nodeText(source, &names[i]); token.IsExported(nm) {
			keep = append(keep, nm)
		}
	}
	if len(keep) == 0 {
		return ""
	}
	rest := ""
	if t := fd.ChildByFieldName("type"); t != nil {
		rest = collapse(string(source[t.StartByte():fd.EndByte()]))
	}
	return strings.Join(keep, ", ") + " " + rest
}

func goEmbeddedName(text string) string {
	text = strings.TrimLeft(text, "*~")
	if i := strings.IndexAny(text, "[ "); i >= 0 {
		text = text[:i]
	}
	if i := strings.LastIndex(text, "."); i >= 0 {
		text = text[i+1:]
	}
	return text
}

func extractGoConsts(source []byte, decl *sitter.Node, d *StructuralData) {
	for _, spec := range goSpecs(decl, "const_spec") {
		for _, n := range childrenByField(spec, "name") {
			if n.Kind() != "identifier" {
				continue
			}
			if nm := nodeText(source, &n); token.IsExported(nm) {
				d.Consts = append(d.Consts, nm)
			}
		}
	}
}

// Decision: Source ranges are 1-based and inclusive. Include decorators/export wrappers
// and immediately adjacent comments so a bounded read keeps local context.
func sourceStartLine(n *sitter.Node) int {
	if parent := n.Parent(); parent != nil && (parent.Kind() == "decorated_definition" || parent.Kind() == "export_statement" || parent.Kind() == "type_declaration") {
		n = parent
	}
	start := n.StartPosition().Row
	for prev := n.PrevNamedSibling(); prev != nil && (prev.Kind() == "comment" || prev.Kind() == "line_comment" || prev.Kind() == "block_comment") && prev.EndPosition().Row+1 >= start; prev = prev.PrevNamedSibling() {
		start = prev.StartPosition().Row
	}
	return int(start) + 1
}
func sourceEndLine(n *sitter.Node) int {
	if parent := n.Parent(); parent != nil && parent.Kind() == "type_declaration" {
		n = parent
	}
	end := n.EndPosition()
	if end.Column == 0 && end.Row > n.StartPosition().Row {
		return int(end.Row)
	}
	return int(end.Row) + 1
}
