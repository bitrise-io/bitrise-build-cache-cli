package xcode_app

import (
	"bytes"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/tailscale/hujson"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/paths"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/utils"
)

const (
	xcprojKindFileReference   = "file-reference"
	xcprojKindFolder          = "folder"
	xcprojIDPrefix            = "id:"
	xcprojProjectBase         = "<PROJECT>/"
	xcprojSpecializedConfigs  = "specialized-configurations"
	xcprojDefaultIndentStep   = "  "
	xcprojMemberName          = "name"
	xcprojMemberFile          = "file"
	xcprojMemberID            = "id"
	xcprojMemberConfiguration = "configurations"
)

var errXcprojRefNotFound = errors.New("no such entry in the project's files tree")

type xcprojLinkPlan struct {
	doc       *xcprojDoc
	xcconfigs []string
}

// prepareXcprojLink edits the project in memory only, so a failure leaves every file untouched.
func prepareXcprojLink(osProxy utils.OsProxy, projectPath string) (*xcprojLinkPlan, error) {
	doc, err := loadXcproj(osProxy, projectPath)
	if err != nil {
		return nil, err
	}

	l := xcprojLinker{doc: doc}
	if err := l.link(); err != nil {
		return nil, fmt.Errorf("%s: %w", doc.filePath, err)
	}

	return &xcprojLinkPlan{doc: doc, xcconfigs: l.xcconfigs}, nil
}

func (p *xcprojLinkPlan) apply(osProxy utils.OsProxy, overridePath string, result *LinkResult) error {
	touched := map[string]struct{}{}
	for _, xcconfigPath := range p.xcconfigs {
		if err := wireXCConfig(osProxy, xcconfigPath, p.doc.siblingPath, overridePath, touched, result); err != nil {
			return err
		}
	}

	return p.doc.write(osProxy)
}

type xcprojUnlinkPlan struct {
	doc       *xcprojDoc
	xcconfigs []string
}

func prepareXcprojUnlink(osProxy utils.OsProxy, projectPath string) (*xcprojUnlinkPlan, error) {
	doc, err := loadXcproj(osProxy, projectPath)
	if err != nil {
		return nil, err
	}

	u := xcprojUnlinker{doc: doc}
	u.unlink()

	return &xcprojUnlinkPlan{doc: doc, xcconfigs: u.xcconfigs}, nil
}

func (p *xcprojUnlinkPlan) apply(osProxy utils.OsProxy, result *UnlinkResult) error {
	visited := map[string]struct{}{}
	for _, xcconfigPath := range p.xcconfigs {
		if err := unwireXCConfig(osProxy, xcconfigPath, p.doc.siblingPath, visited, result); err != nil {
			return err
		}
	}

	return p.doc.write(osProxy)
}

// Private — linking

type xcprojLinker struct {
	doc         *xcprojDoc
	xcconfigs   []string
	needSibling bool
}

func (l *xcprojLinker) link() error {
	root := l.doc.rootObject()
	projectConfigs := readConfigs(memberValue(root, xcprojMemberConfiguration))
	for _, cfg := range projectConfigs {
		if err := l.wireConfig("project", cfg); err != nil {
			return err
		}
	}

	if targets, ok := arrayOf(memberValue(root, "targets")); ok {
		for i := range targets.Elements {
			target, ok := targets.Elements[i].Value.(*hujson.Object)
			if !ok {
				continue
			}
			if err := l.wireTarget(target, projectConfigs); err != nil {
				return err
			}
		}
	}

	if !l.needSibling {
		return nil
	}

	return l.doc.ensureSiblingFileEntry()
}

func (l *xcprojLinker) wireConfig(owner string, cfg xcprojConfig) error {
	file := cfg.file()
	if file == nil {
		l.doc.attachSibling(cfg)
		l.useSibling()

		return nil
	}

	xcconfigPath, needsEntry, err := l.doc.resolveConfigFile(file.Value)
	if err != nil {
		return fmt.Errorf("%s configuration %q: xcconfig reference %s: %w", owner, cfg.name, packTrimmed(file.Value), err)
	}
	if needsEntry {
		l.useSibling()
	}
	l.xcconfigs = appendUnique(l.xcconfigs, xcconfigPath)

	return nil
}

func (l *xcprojLinker) useSibling() {
	l.needSibling = true
	l.xcconfigs = appendUnique(l.xcconfigs, l.doc.siblingPath)
}

func (l *xcprojLinker) wireTarget(target *hujson.Object, projectConfigs []xcprojConfig) error {
	name, ok := stringMember(target, xcprojMemberName)
	if !ok {
		return errors.New("a target has no name")
	}
	owner := fmt.Sprintf("target %q", name)

	var spec *hujson.Array
	if v := memberValue(target, xcprojSpecializedConfigs); v != nil {
		if spec, ok = v.Value.(*hujson.Array); !ok {
			return fmt.Errorf("%s: %s is not a list", owner, xcprojSpecializedConfigs)
		}
	}

	var missing []hujson.ValueTrimmed
	for _, pc := range projectConfigs {
		entry, found := findConfig(spec, pc.name)
		if !found {
			missing = append(missing, siblingConfigObject(pc.nameLit))
			l.useSibling()

			continue
		}
		if err := l.wireConfig(owner, entry); err != nil {
			return err
		}
	}

	switch {
	case len(missing) == 0:
	case spec != nil:
		l.doc.appendElements(spec, target.Members[memberIndex(target, xcprojSpecializedConfigs)].Name.BeforeExtra, missing)
	default:
		l.doc.addSpecializedConfigs(target, missing)
	}

	return nil
}

// Private — unlinking

type xcprojUnlinker struct {
	doc       *xcprojDoc
	xcconfigs []string
}

func (u *xcprojUnlinker) unlink() {
	root := u.doc.rootObject()
	for _, cfg := range readConfigs(memberValue(root, xcprojMemberConfiguration)) {
		if !u.pointsAtSibling(cfg) {
			continue
		}
		if obj := cfg.object(); isPlainConfigObject(obj) {
			cfg.elem.Value = cfg.nameLit
		} else {
			removeMember(obj, memberIndex(obj, xcprojMemberFile))
		}
	}

	if targets, ok := arrayOf(memberValue(root, "targets")); ok {
		for i := range targets.Elements {
			if target, ok := targets.Elements[i].Value.(*hujson.Object); ok {
				u.unlinkTarget(target)
			}
		}
	}

	files := u.doc.filesArray()
	for i := len(u.doc.topLevel) - 1; i >= 0; i-- {
		node := u.doc.topLevel[i]
		if node.kind != xcprojKindFileReference {
			continue
		}
		if p, err := u.doc.nodePath(node); err == nil && p == u.doc.siblingPath {
			removeElement(files, node.index)
		}
	}
}

func (u *xcprojUnlinker) unlinkTarget(target *hujson.Object) {
	specIndex := memberIndex(target, xcprojSpecializedConfigs)
	if specIndex < 0 {
		return
	}
	spec, ok := target.Members[specIndex].Value.Value.(*hujson.Array)
	if !ok {
		return
	}

	removed := false
	for i := len(spec.Elements) - 1; i >= 0; i-- {
		cfg, ok := readConfig(&spec.Elements[i])
		if !ok || !u.pointsAtSibling(cfg) {
			continue
		}
		if obj := cfg.object(); isPlainConfigObject(obj) {
			removeElement(spec, i)
			removed = true
		} else {
			removeMember(obj, memberIndex(obj, xcprojMemberFile))
		}
	}

	if removed && len(spec.Elements) == 0 {
		removeMember(target, specIndex)
	}
}

// pointsAtSibling records every resolvable xcconfig; unresolvable references are not ours.
func (u *xcprojUnlinker) pointsAtSibling(cfg xcprojConfig) bool {
	file := cfg.file()
	if file == nil {
		return false
	}
	xcconfigPath, _, err := u.doc.resolveConfigFile(file.Value)
	if err != nil {
		return false
	}
	u.xcconfigs = appendUnique(u.xcconfigs, xcconfigPath)

	return xcconfigPath == u.doc.siblingPath
}

// Private — document

type xcprojDoc struct {
	filePath       string
	original       string
	root           hujson.Value
	projDir        string
	siblingPath    string
	filesIndex     int
	topLevel       []*fileNode
	byID           map[string][]*fileNode
	indentStep     string
	trailingCommas bool
}

type fileNode struct {
	kind     string
	id       string
	name     string
	path     string
	index    int
	parent   *fileNode
	children []*fileNode
}

func loadXcproj(osProxy utils.OsProxy, projectPath string) (*xcprojDoc, error) {
	filePath := filepath.Join(projectPath, paths.XcodeProjectXcprojFileName)

	content, found, err := osProxy.ReadFileIfExists(filePath)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", filePath, err)
	}
	if !found {
		return nil, fmt.Errorf("missing %s", filePath)
	}

	// The parsed tree aliases its input, so it gets its own copy.
	root, err := hujson.Parse([]byte(content))
	if err != nil {
		return nil, fmt.Errorf("parse %s (Xcode writes JSON with comments and trailing commas; other JSON5 syntax, such as unquoted keys or single-quoted strings, is not supported): %w", filePath, err)
	}
	rootObj, ok := root.Value.(*hujson.Object)
	if !ok {
		return nil, fmt.Errorf("parse %s: top level is not an object", filePath)
	}

	if caps, ok := arrayOf(memberValue(rootObj, "required-capabilities")); ok && len(caps.Elements) > 0 {
		names := make([]string, 0, len(caps.Elements))
		for _, c := range caps.Elements {
			names = append(names, packTrimmed(c.Value))
		}

		return nil, fmt.Errorf("%s requires capabilities this tool does not support: %s", filePath, strings.Join(names, ", "))
	}

	filesIndex := memberIndex(rootObj, "files")
	files, ok := arrayOf(memberValue(rootObj, "files"))
	if !ok {
		return nil, fmt.Errorf("%s has no files list", filePath)
	}

	projDir := filepath.Dir(projectPath)
	doc := &xcprojDoc{
		filePath:    filePath,
		original:    content,
		root:        root,
		projDir:     projDir,
		siblingPath: filepath.Join(projDir, paths.XcodeAppSiblingXCConfigFileName),
		filesIndex:  filesIndex,
		byID:        map[string][]*fileNode{},
	}
	doc.topLevel = doc.indexNodes(files, nil)
	doc.indentStep, doc.trailingCommas = detectLayout(rootObj)

	return doc, nil
}

func (d *xcprojDoc) rootObject() *hujson.Object {
	return d.root.Value.(*hujson.Object) //nolint:forcetypeassert // checked in loadXcproj
}

func (d *xcprojDoc) filesArray() *hujson.Array {
	return d.rootObject().Members[d.filesIndex].Value.Value.(*hujson.Array) //nolint:forcetypeassert // checked in loadXcproj
}

func (d *xcprojDoc) write(osProxy utils.OsProxy) error {
	packed := d.root.Pack()
	if string(packed) == d.original {
		return nil
	}
	if _, err := hujson.Parse(bytes.Clone(packed)); err != nil {
		return fmt.Errorf("edited %s no longer parses: %w", d.filePath, err)
	}
	if err := osProxy.WriteFile(d.filePath, packed, 0o644); err != nil { //nolint:gosec // Xcode must read the project file
		return fmt.Errorf("write %s: %w", d.filePath, err)
	}

	return nil
}

func (d *xcprojDoc) indexNodes(arr *hujson.Array, parent *fileNode) []*fileNode {
	nodes := make([]*fileNode, 0, len(arr.Elements))
	for i := range arr.Elements {
		obj, ok := arr.Elements[i].Value.(*hujson.Object)
		if !ok {
			continue
		}

		node := &fileNode{kind: xcprojKindFileReference, index: i, parent: parent}
		if kind, ok := stringMember(obj, "kind"); ok {
			node.kind = kind
		}
		node.id, _ = stringMember(obj, xcprojMemberID)
		node.path, _ = stringMember(obj, "path")
		if name, ok := stringMember(obj, xcprojMemberName); ok {
			node.name = name
		} else {
			node.name = lastPathComponent(xcprojPathTail(node.path))
		}
		if node.id != "" {
			d.byID[node.id] = append(d.byID[node.id], node)
		}
		if children, ok := arrayOf(memberValue(obj, "children")); ok {
			node.children = d.indexNodes(children, node)
		}
		nodes = append(nodes, node)
	}

	return nodes
}

// nodePath resolves a files-tree entry to disk; bases that need build settings are rejected.
func (d *xcprojDoc) nodePath(node *fileNode) (string, error) {
	switch {
	case strings.HasPrefix(node.path, xcprojProjectBase):
		return filepath.Join(d.projDir, node.path[len(xcprojProjectBase):]), nil
	case strings.HasPrefix(node.path, "<"), strings.HasPrefix(node.path, "~"):
		return "", fmt.Errorf("unsupported path base in %q: only group-relative, <PROJECT>/ and absolute paths are supported", node.path)
	case strings.HasPrefix(node.path, "/"):
		return filepath.Clean(node.path), nil
	}

	rel, err := unescapeXcprojPath(node.path)
	if err != nil {
		return "", err
	}
	parentDir := d.projDir
	if node.parent != nil {
		if parentDir, err = d.nodePath(node.parent); err != nil {
			return "", err
		}
	}

	return filepath.Join(parentDir, rel), nil
}

// resolveConfigFile treats a dangling reference by the sibling's bare name as ours, needing its files entry back.
func (d *xcprojDoc) resolveConfigFile(ref hujson.ValueTrimmed) (string, bool, error) {
	resolved, err := d.resolveRef(ref)
	if errors.Is(err, errXcprojRefNotFound) {
		if lit, ok := ref.(hujson.Literal); ok && lit.Kind() == '"' && lit.String() == paths.XcodeAppSiblingXCConfigFileName {
			return d.siblingPath, true, nil
		}
	}
	if err != nil {
		return "", false, err
	}

	return resolved, false, nil
}

func (d *xcprojDoc) resolveRef(ref hujson.ValueTrimmed) (string, error) {
	obj, ok := ref.(*hujson.Object)
	if !ok {
		return d.resolveTreeRefPath(ref)
	}

	anchor := memberValue(obj, "anchor")
	if anchor == nil {
		return "", errors.New("reference has no anchor")
	}
	dir, err := d.resolveTreeRefPath(anchor.Value)
	if err != nil {
		return "", err
	}
	relPath := memberValue(obj, "relative-path")
	if relPath == nil {
		return dir, nil
	}
	components, err := parseNamePath(relPath.Value)
	if err != nil {
		return "", err
	}

	return joinNamePath(dir, components), nil
}

func (d *xcprojDoc) resolveTreeRefPath(ref hujson.ValueTrimmed) (string, error) {
	if lit, ok := ref.(hujson.Literal); ok && lit.Kind() == '"' && strings.HasPrefix(lit.String(), xcprojIDPrefix) {
		id := strings.TrimPrefix(lit.String(), xcprojIDPrefix)
		switch nodes := d.byID[id]; len(nodes) {
		case 0:
			return "", fmt.Errorf("id %s: %w", id, errXcprojRefNotFound)
		case 1:
			return d.nodePath(nodes[0])
		default:
			return "", fmt.Errorf("id %s is used by more than one entry", id)
		}
	}

	components, err := parseNamePath(ref)
	if err != nil {
		return "", err
	}
	node, rest, err := d.walk(components)
	if err != nil {
		return "", err
	}
	dir, err := d.nodePath(node)
	if err != nil {
		return "", err
	}

	return joinNamePath(dir, rest), nil
}

// walk follows a name path from the top level; inside a synced folder the rest is a filesystem path.
func (d *xcprojDoc) walk(components []namePathComponent) (*fileNode, []namePathComponent, error) {
	var current *fileNode
	for i, c := range components {
		switch {
		case c.relative && c.name == ".":
			continue
		case c.relative:
			if current == nil {
				return nil, nil, errors.New("name path climbs above the files tree")
			}
			current = current.parent

			continue
		}

		candidates := d.topLevel
		if current != nil {
			candidates = current.children
		}
		var match *fileNode
		for _, candidate := range candidates {
			if candidate.name != c.name {
				continue
			}
			if match != nil {
				return nil, nil, fmt.Errorf("name %q matches more than one entry", c.name)
			}
			match = candidate
		}
		if match == nil {
			return nil, nil, fmt.Errorf("%q: %w", c.name, errXcprojRefNotFound)
		}
		current = match
		if current.kind == xcprojKindFolder {
			return current, components[i+1:], nil
		}
	}

	if current == nil {
		return nil, nil, errors.New("name path names no entry")
	}

	return current, nil, nil
}

// ensureSiblingFileEntry makes the sibling's bare name resolve, reusing a matching top-level entry.
func (d *xcprojDoc) ensureSiblingFileEntry() error {
	var match *fileNode
	for _, node := range d.topLevel {
		if node.name != paths.XcodeAppSiblingXCConfigFileName {
			continue
		}
		if match != nil {
			return d.siblingCollisionError()
		}
		match = node
	}

	if match == nil {
		files := d.filesArray()
		entry := &hujson.Object{
			Members:    []hujson.ObjectMember{compactMember("path", hujson.String(paths.XcodeAppSiblingXCConfigFileName))},
			AfterExtra: hujson.Extra(" "),
		}
		d.insertElement(files, 0, d.rootObject().Members[d.filesIndex].Name.BeforeExtra, entry)

		return nil
	}

	if p, err := d.nodePath(match); err != nil || p != d.siblingPath || match.kind != xcprojKindFileReference {
		return d.siblingCollisionError()
	}

	return nil
}

func (d *xcprojDoc) siblingCollisionError() error {
	return fmt.Errorf("the files list already has a top-level entry named %s that is not %s: rename or remove it",
		paths.XcodeAppSiblingXCConfigFileName, d.siblingPath)
}

func (d *xcprojDoc) attachSibling(cfg xcprojConfig) {
	obj := cfg.object()
	if obj == nil {
		cfg.elem.Value = siblingConfigObject(cfg.nameLit)

		return
	}

	at := memberIndex(obj, xcprojMemberName)
	layout := obj.Members[at]
	insertMember(obj, at+1, hujson.ObjectMember{
		Name: hujson.Value{
			BeforeExtra: lineBreakAndIndent(layout.Name.BeforeExtra),
			Value:       hujson.String(xcprojMemberFile),
			AfterExtra:  bytes.Clone(layout.Name.AfterExtra),
		},
		Value: hujson.Value{
			BeforeExtra: bytes.Clone(layout.Value.BeforeExtra),
			Value:       hujson.String(paths.XcodeAppSiblingXCConfigFileName),
		},
	})
}

func (d *xcprojDoc) addSpecializedConfigs(target *hujson.Object, values []hujson.ValueTrimmed) {
	index := slices.IndexFunc(target.Members, func(m hujson.ObjectMember) bool {
		return followsSpecializedConfigs(memberName(m))
	})
	layout := target.Members[len(target.Members)-1]
	if index < 0 {
		index = len(target.Members)
	} else {
		layout = target.Members[index]
	}

	member := hujson.ObjectMember{
		Name: hujson.Value{
			BeforeExtra: lineBreakAndIndent(layout.Name.BeforeExtra),
			Value:       hujson.String(xcprojSpecializedConfigs),
			AfterExtra:  bytes.Clone(layout.Name.AfterExtra),
		},
		Value: hujson.Value{BeforeExtra: bytes.Clone(layout.Value.BeforeExtra)},
	}
	arr := &hujson.Array{}
	d.appendElements(arr, member.Name.BeforeExtra, values)
	member.Value.Value = arr
	insertMember(target, index, member)
}

func (d *xcprojDoc) appendElements(arr *hujson.Array, memberBefore hujson.Extra, values []hujson.ValueTrimmed) {
	for _, v := range values {
		d.insertElement(arr, len(arr.Elements), memberBefore, v)
	}
}

// insertElement copies the layout of a neighbouring element, or of the owning member for an empty list.
func (d *xcprojDoc) insertElement(arr *hujson.Array, index int, memberBefore hujson.Extra, v hujson.ValueTrimmed) {
	el := hujson.Value{Value: v}

	switch {
	case len(arr.Elements) == 0:
		indent := lineBreakAndIndent(memberBefore)
		if bytes.ContainsRune(indent, '\n') {
			el.BeforeExtra = append(bytes.Clone(indent), d.indentStep...)
			if d.trailingCommas {
				el.AfterExtra = hujson.Extra{}
			}
		} else {
			indent = hujson.Extra(" ")
			el.BeforeExtra = hujson.Extra(" ")
		}
		if isBlank(arr.AfterExtra) {
			arr.AfterExtra = indent
		}
	case index == len(arr.Elements):
		last := &arr.Elements[index-1]
		el.BeforeExtra = lineBreakAndIndent(last.BeforeExtra)
		moveTrailingComma(last, &el)
	default:
		el.BeforeExtra = lineBreakAndIndent(arr.Elements[index].BeforeExtra)
	}

	arr.Elements = slices.Insert(arr.Elements, index, el)
}

func detectLayout(root *hujson.Object) (string, bool) {
	if len(root.Members) == 0 {
		return xcprojDefaultIndentStep, true
	}

	step := xcprojDefaultIndentStep
	before := root.Members[0].Name.BeforeExtra
	if i := bytes.LastIndexByte(before, '\n'); i >= 0 {
		if indent := before[i+1:]; len(indent) > 0 && len(bytes.Trim(indent, " \t")) == 0 {
			step = string(indent)
		}
	}

	return step, root.Members[len(root.Members)-1].Value.AfterExtra != nil
}

// Private — configurations

type xcprojConfig struct {
	name    string
	nameLit hujson.Literal
	elem    *hujson.Value
}

func (c xcprojConfig) object() *hujson.Object {
	obj, _ := c.elem.Value.(*hujson.Object)

	return obj
}

func (c xcprojConfig) file() *hujson.Value {
	if obj := c.object(); obj != nil {
		return memberValue(obj, xcprojMemberFile)
	}

	return nil
}

// readConfig accepts both encodings Xcode writes: a bare name, or an object with name and optional id / file.
func readConfig(elem *hujson.Value) (xcprojConfig, bool) {
	lit, ok := elem.Value.(hujson.Literal)
	if obj, isObj := elem.Value.(*hujson.Object); isObj {
		if v := memberValue(obj, xcprojMemberName); v != nil {
			lit, ok = v.Value.(hujson.Literal)
		}
	}
	if !ok || lit.Kind() != '"' {
		return xcprojConfig{}, false
	}

	return xcprojConfig{name: lit.String(), nameLit: lit, elem: elem}, true
}

func readConfigs(list *hujson.Value) []xcprojConfig {
	arr, ok := arrayOf(list)
	if !ok {
		return nil
	}

	out := make([]xcprojConfig, 0, len(arr.Elements))
	for i := range arr.Elements {
		if cfg, ok := readConfig(&arr.Elements[i]); ok {
			out = append(out, cfg)
		}
	}

	return out
}

func findConfig(spec *hujson.Array, name string) (xcprojConfig, bool) {
	if spec == nil {
		return xcprojConfig{}, false
	}
	for _, cfg := range readConfigs(&hujson.Value{Value: spec}) {
		if cfg.name == name {
			return cfg, true
		}
	}

	return xcprojConfig{}, false
}

// isPlainConfigObject reports an entry that only carries our file, so unlink can drop it whole.
func isPlainConfigObject(obj *hujson.Object) bool {
	return obj != nil && len(obj.Members) == 2 && memberIndex(obj, xcprojMemberName) >= 0 && memberIndex(obj, xcprojMemberFile) >= 0
}

func siblingConfigObject(nameLit hujson.Literal) *hujson.Object {
	return &hujson.Object{
		Members: []hujson.ObjectMember{
			compactMember(xcprojMemberName, bytes.Clone(nameLit)),
			compactMember(xcprojMemberFile, hujson.String(paths.XcodeAppSiblingXCConfigFileName)),
		},
		AfterExtra: hujson.Extra(" "),
	}
}

func followsSpecializedConfigs(member string) bool {
	switch member {
	case "dependencies", "build-phases", "build-rules", "package-product-members", "build-settings",
		"pass-build-settings-in-environment":
		return true
	default:
		return strings.HasPrefix(member, "build-tool-")
	}
}

// Private — name paths

type namePathComponent struct {
	name     string
	relative bool
}

func parseNamePath(v hujson.ValueTrimmed) ([]namePathComponent, error) {
	switch t := v.(type) {
	case hujson.Literal:
		if t.Kind() != '"' {
			break
		}
		parts := strings.Split(t.String(), "/")
		out := make([]namePathComponent, 0, len(parts))
		for _, part := range parts {
			out = append(out, namePathComponent{name: part, relative: part == "." || part == ".."})
		}

		return out, nil
	case *hujson.Array:
		out := make([]namePathComponent, 0, len(t.Elements))
		for _, el := range t.Elements {
			if lit, ok := el.Value.(hujson.Literal); ok && lit.Kind() == '"' {
				s := lit.String()
				out = append(out, namePathComponent{name: s, relative: s == "." || s == ".."})

				continue
			}
			obj, ok := el.Value.(*hujson.Object)
			if !ok {
				return nil, fmt.Errorf("unsupported name path component %s", packTrimmed(el.Value))
			}
			name, ok := stringMember(obj, xcprojMemberName)
			if !ok {
				return nil, fmt.Errorf("unsupported name path component %s", packTrimmed(el.Value))
			}
			out = append(out, namePathComponent{name: name})
		}

		return out, nil
	}

	return nil, fmt.Errorf("unsupported reference %s", packTrimmed(v))
}

func joinNamePath(dir string, components []namePathComponent) string {
	elems := make([]string, 0, len(components)+1)
	elems = append(elems, dir)
	for _, c := range components {
		elems = append(elems, c.name)
	}

	return filepath.Join(elems...)
}

// xcprojPathTail strips the path base, for deriving an entry's default name.
func xcprojPathTail(p string) string {
	if strings.HasPrefix(p, "<") {
		if i := strings.Index(p, ">/"); i >= 0 {
			return p[i+2:]
		}

		return p
	}
	if unescaped, err := unescapeXcprojPath(p); err == nil {
		return unescaped
	}

	return p
}

func lastPathComponent(p string) string {
	trimmed := strings.TrimRight(p, "/")
	if trimmed == "" {
		return p
	}

	return trimmed[strings.LastIndexByte(trimmed, '/')+1:]
}

// unescapeXcprojPath undoes the `\<` and `\\` escapes of a group-relative path.
func unescapeXcprojPath(p string) (string, error) {
	if !strings.ContainsRune(p, '\\') {
		return p, nil
	}

	var b strings.Builder
	for i := 0; i < len(p); i++ {
		if p[i] != '\\' {
			b.WriteByte(p[i])

			continue
		}
		i++
		if i == len(p) || (p[i] != '<' && p[i] != '\\') {
			return "", fmt.Errorf("invalid escape sequence in path %q", p)
		}
		b.WriteByte(p[i])
	}

	return b.String(), nil
}

// Private — hujson helpers

func arrayOf(v *hujson.Value) (*hujson.Array, bool) {
	if v == nil {
		return nil, false
	}
	arr, ok := v.Value.(*hujson.Array)

	return arr, ok
}

func stringMember(obj *hujson.Object, name string) (string, bool) {
	v := memberValue(obj, name)
	if v == nil {
		return "", false
	}
	lit, ok := v.Value.(hujson.Literal)
	if !ok || lit.Kind() != '"' {
		return "", false
	}

	return lit.String(), true
}

func memberValue(obj *hujson.Object, name string) *hujson.Value {
	if i := memberIndex(obj, name); i >= 0 {
		return &obj.Members[i].Value
	}

	return nil
}

func memberIndex(obj *hujson.Object, name string) int {
	return slices.IndexFunc(obj.Members, func(m hujson.ObjectMember) bool {
		return memberName(m) == name
	})
}

func memberName(m hujson.ObjectMember) string {
	lit, ok := m.Name.Value.(hujson.Literal)
	if !ok {
		return ""
	}

	return lit.String()
}

func compactMember(name string, value hujson.Literal) hujson.ObjectMember {
	return hujson.ObjectMember{
		Name:  hujson.Value{BeforeExtra: hujson.Extra(" "), Value: hujson.String(name)},
		Value: hujson.Value{BeforeExtra: hujson.Extra(" "), Value: value},
	}
}

func insertMember(obj *hujson.Object, index int, m hujson.ObjectMember) {
	if index == len(obj.Members) && index > 0 {
		moveTrailingComma(&obj.Members[index-1].Value, &m.Value)
	}
	obj.Members = slices.Insert(obj.Members, index, m)
}

func removeMember(obj *hujson.Object, index int) {
	if last := len(obj.Members) - 1; index == last && index > 0 {
		moveTrailingComma(&obj.Members[index].Value, &obj.Members[index-1].Value)
	}
	obj.Members = slices.Delete(obj.Members, index, index+1)
}

func removeElement(arr *hujson.Array, index int) {
	if last := len(arr.Elements) - 1; index == last && index > 0 {
		moveTrailingComma(&arr.Elements[index], &arr.Elements[index-1])
	}
	arr.Elements = slices.Delete(arr.Elements, index, index+1)
	if len(arr.Elements) == 0 && isBlank(arr.AfterExtra) {
		arr.AfterExtra = nil
	}
}

// moveTrailingComma hands a list's trailing comma to its new last value: hujson writes one only while AfterExtra is non-nil.
func moveTrailingComma(from, to *hujson.Value) {
	to.AfterExtra = from.AfterExtra
	if from.AfterExtra != nil {
		from.AfterExtra = hujson.Extra{}
	}
}

// lineBreakAndIndent keeps the line break and indentation of extra, dropping any comment.
func lineBreakAndIndent(extra hujson.Extra) hujson.Extra {
	if end := bytes.IndexFunc(extra, func(r rune) bool { return !unicode.IsSpace(r) }); end >= 0 {
		extra = extra[:end]
	}
	if i := bytes.LastIndexByte(extra, '\n'); i >= 0 {
		if i > 0 && extra[i-1] == '\r' {
			i--
		}
		extra = extra[i:]
	}

	return bytes.Clone(extra)
}

func isBlank(extra hujson.Extra) bool {
	return len(bytes.TrimSpace(extra)) == 0
}

func packTrimmed(v hujson.ValueTrimmed) string {
	return string(hujson.Value{Value: v}.Pack())
}
