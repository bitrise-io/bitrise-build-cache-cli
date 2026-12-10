package xcode_app

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/tailscale/hujson"

	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/paths"
	"github.com/bitrise-io/bitrise-build-cache-cli/v3/internal/utils"
)

const (
	xcprojKindFileReference  = "file-reference"
	xcprojIDPrefix           = "id:"
	xcprojProjectBase        = "<PROJECT>/"
	xcprojSpecializedConfigs = "specialized-configurations"
)

var (
	errXcprojRefNotFound  = errors.New("no such entry in the project's files tree")
	errXcprojRefAmbiguous = errors.New("matches more than one entry")
)

type xcprojLinker struct {
	doc         *xcprojDoc
	xcconfigs   []string
	needSibling bool
	packed      []byte
}

// prepareXcprojLink edits the project in memory only, so a failure leaves every file untouched.
func prepareXcprojLink(osProxy utils.OsProxy, projectPath string) (*xcprojLinker, error) {
	doc, err := loadXcproj(osProxy, projectPath)
	if err != nil {
		return nil, err
	}

	linker, err := newXcprojLinker(doc)
	if err != nil {
		return nil, err
	}
	for _, xcconfigPath := range linker.xcconfigs {
		if err := checkXCConfigPath(osProxy, xcconfigPath); err != nil {
			return nil, fmt.Errorf("%s: %w", doc.filePath, err)
		}
		dirExists, err := fileExists(osProxy, filepath.Dir(xcconfigPath))
		switch {
		case err != nil:
			return nil, fmt.Errorf("%s: %w", doc.filePath, err)
		case !dirExists:
			return nil, fmt.Errorf("%s: cannot create %s: its directory does not exist", doc.filePath, xcconfigPath)
		}
	}

	return linker, nil
}

// checkXCConfigPath accepts a missing file, which link creates when its directory exists.
func checkXCConfigPath(osProxy utils.OsProxy, xcconfigPath string) error {
	info, err := osProxy.Stat(xcconfigPath)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		// Reads would see the link as existing, then fail following it.
		if _, lerr := osProxy.Lstat(xcconfigPath); lerr == nil {
			return fmt.Errorf("%s is a symlink to a missing file", xcconfigPath)
		}

		return nil
	case err != nil:
		return fmt.Errorf("stat %s: %w", xcconfigPath, err)
	case info.IsDir():
		return fmt.Errorf("%s is a directory, not an xcconfig", xcconfigPath)
	}

	return nil
}

func newXcprojLinker(doc *xcprojDoc) (*xcprojLinker, error) {
	l := &xcprojLinker{doc: doc}
	if err := l.link(); err != nil {
		return nil, fmt.Errorf("%s: %w", doc.filePath, err)
	}

	packed, err := doc.pack()
	if err != nil {
		return nil, err
	}
	l.packed = packed

	return l, nil
}

func (l *xcprojLinker) apply(osProxy utils.OsProxy, overridePath string, result *LinkResult) error {
	touched := map[string]struct{}{}
	for _, xcconfigPath := range l.xcconfigs {
		if err := wireXCConfig(osProxy, xcconfigPath, l.doc.siblingPath, overridePath, touched, result); err != nil {
			return err
		}
	}

	return l.doc.write(osProxy, l.packed)
}

func (l *xcprojLinker) link() error {
	root := l.doc.rootObj
	projectConfigs := readConfigs(memberValue(root, "configurations"))
	if len(projectConfigs) == 0 {
		return errors.New("the project has no build configurations to link")
	}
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
	name, ok := stringMember(target, "name")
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

type xcprojUnlinker struct {
	osProxy    utils.OsProxy
	doc        *xcprojDoc
	xcconfigs  []string
	unresolved []string
	packed     []byte
}

func prepareXcprojUnlink(osProxy utils.OsProxy, projectPath string) (*xcprojUnlinker, error) {
	doc, err := loadXcproj(osProxy, projectPath)
	if err != nil {
		return nil, err
	}

	return newXcprojUnlinker(osProxy, doc)
}

func newXcprojUnlinker(osProxy utils.OsProxy, doc *xcprojDoc) (*xcprojUnlinker, error) {
	u := &xcprojUnlinker{osProxy: osProxy, doc: doc}
	if err := u.unlink(); err != nil {
		return nil, fmt.Errorf("%s: %w", doc.filePath, err)
	}

	packed, err := doc.pack()
	if err != nil {
		return nil, err
	}
	u.packed = packed

	return u, nil
}

func (u *xcprojUnlinker) writeProject(osProxy utils.OsProxy) error {
	return u.doc.write(osProxy, u.packed)
}

func (u *xcprojUnlinker) unwire(osProxy utils.OsProxy, result *UnlinkResult) error {
	visited := map[string]struct{}{}
	for _, xcconfigPath := range u.xcconfigs {
		if err := unwireXCConfig(osProxy, xcconfigPath, u.doc.siblingPath, visited, result); err != nil {
			return err
		}
	}
	for _, ref := range u.unresolved {
		result.UnresolvedRefs = appendUnique(result.UnresolvedRefs, ref)
	}

	return nil
}

func (u *xcprojUnlinker) unlink() error {
	root := u.doc.rootObj
	projectConfigs := readConfigs(memberValue(root, "configurations"))
	for _, cfg := range projectConfigs {
		if u.pointsAtSibling(cfg, true) && detachSibling(cfg) {
			cfg.elem.Value = cfg.nameLit
		}
	}

	if targets, ok := arrayOf(memberValue(root, "targets")); ok {
		for i := range targets.Elements {
			if target, ok := targets.Elements[i].Value.(*hujson.Object); ok {
				u.unlinkTarget(target, projectConfigs)
			}
		}
	}

	removedEntry := false
	// Reverse walk order removes later elements of a list first, so indexes stay valid.
	for i := len(u.doc.nodes) - 1; i >= 0; i-- {
		node := u.doc.nodes[i]
		if node.kind != xcprojKindFileReference {
			continue
		}
		if p, err := u.doc.nodePath(node); err == nil && p == u.doc.siblingPath {
			removeElement(node.list, node.index)
			removedEntry = true
		}
	}

	// Unwire the sibling along with its entry, even when no configuration references it any more.
	if removedEntry {
		u.xcconfigs = appendUnique(u.xcconfigs, u.doc.siblingPath)
	}
	if !slices.Contains(u.xcconfigs, u.doc.siblingPath) {
		return nil
	}
	if err := checkXCConfigPath(u.osProxy, u.doc.siblingPath); err != nil {
		return fmt.Errorf("%w: remove it and re-run unlink", err)
	}

	return nil
}

func (u *xcprojUnlinker) unlinkTarget(target *hujson.Object, projectConfigs []xcprojConfig) {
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
		if ok && u.pointsAtSibling(cfg, isProjectConfig(projectConfigs, cfg.name)) && detachSibling(cfg) {
			removeElement(spec, i)
			removed = true
		}
	}

	if removed && len(spec.Elements) == 0 {
		removeMember(target, specIndex)
	}
}

// pointsAtSibling records every resolvable xcconfig; an unresolvable reference is left in place.
func (u *xcprojUnlinker) pointsAtSibling(cfg xcprojConfig, reportUnresolved bool) bool {
	file := cfg.file()
	if file == nil {
		return false
	}
	xcconfigPath, _, err := u.doc.resolveConfigFile(file.Value)
	// The sibling is checked in unlink, which fails instead: unresolved, it would dangle once its files entry goes.
	if err == nil && xcconfigPath != u.doc.siblingPath {
		err = checkXCConfigPath(u.osProxy, xcconfigPath)
	}
	if err != nil {
		if reportUnresolved {
			u.unresolved = appendUnique(u.unresolved, fmt.Sprintf("%s in %s (%v)", packTrimmed(file.Value), u.doc.filePath, err))
		}

		return false
	}
	u.xcconfigs = appendUnique(u.xcconfigs, xcconfigPath)

	return xcconfigPath == u.doc.siblingPath
}

func isProjectConfig(projectConfigs []xcprojConfig, name string) bool {
	return slices.ContainsFunc(projectConfigs, func(pc xcprojConfig) bool { return pc.name == name })
}

// detachSibling drops the file member, or reports that the entry only carries our file and goes whole.
func detachSibling(cfg xcprojConfig) bool {
	obj := cfg.object()
	if len(obj.Members) == 2 && memberIndex(obj, "id") < 0 {
		return true
	}
	removeMember(obj, memberIndex(obj, "file"))

	return false
}

type xcprojDoc struct {
	filePath       string
	original       string
	root           hujson.Value
	rootObj        *hujson.Object
	files          *hujson.Array
	filesIndent    hujson.Extra
	projDir        string
	siblingPath    string
	topLevel       []*fileNode
	nodes          []*fileNode
	byID           map[string][]*fileNode
	indentStep     string
	trailingCommas bool
}

type fileNode struct {
	kind     string
	id       string
	name     string
	path     string
	list     *hujson.Array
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
	if filesIndex < 0 {
		return nil, fmt.Errorf("%s has no files list", filePath)
	}
	filesMember := rootObj.Members[filesIndex]
	files, ok := filesMember.Value.Value.(*hujson.Array)
	if !ok {
		return nil, fmt.Errorf("%s has no files list", filePath)
	}

	projDir := filepath.Dir(projectPath)
	doc := &xcprojDoc{
		filePath:    filePath,
		original:    content,
		root:        root,
		rootObj:     rootObj,
		files:       files,
		filesIndent: filesMember.Name.BeforeExtra,
		projDir:     projDir,
		siblingPath: filepath.Join(projDir, paths.XcodeAppSiblingXCConfigFileName),
		byID:        map[string][]*fileNode{},
	}
	doc.topLevel = doc.indexNodes(files, nil)
	doc.indentStep, doc.trailingCommas = detectLayout(rootObj)

	return doc, nil
}

// pack returns nil when the edits left the file unchanged.
func (d *xcprojDoc) pack() ([]byte, error) {
	packed := d.root.Pack()
	if string(packed) == d.original {
		return nil, nil
	}
	if _, err := hujson.Parse(bytes.Clone(packed)); err != nil {
		return nil, fmt.Errorf("edited %s no longer parses: %w", d.filePath, err)
	}

	return packed, nil
}

func (d *xcprojDoc) write(osProxy utils.OsProxy, packed []byte) error {
	if packed == nil {
		return nil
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

		node := &fileNode{kind: xcprojKindFileReference, list: arr, index: i, parent: parent}
		if kind, ok := stringMember(obj, "kind"); ok {
			node.kind = kind
		}
		node.id, _ = stringMember(obj, "id")
		node.path, _ = stringMember(obj, "path")
		node.name = defaultNodeName(node.path)
		if name, ok := stringMember(obj, "name"); ok && namedByMember(node.kind) {
			node.name = name
		}
		if node.id != "" {
			d.byID[node.id] = append(d.byID[node.id], node)
		}
		d.nodes = append(d.nodes, node)
		if children, ok := arrayOf(memberValue(obj, "children")); ok {
			node.children = d.indexNodes(children, node)
		}
		nodes = append(nodes, node)
	}

	return nodes
}

func (d *xcprojDoc) nodePath(node *fileNode) (string, error) {
	switch {
	case strings.HasPrefix(node.path, xcprojProjectBase):
		return filepath.Join(d.projDir, node.path[len(xcprojProjectBase):]), nil
	case strings.HasPrefix(node.path, "<"), strings.HasPrefix(node.path, "~"):
		return "", fmt.Errorf("unsupported path base in %q: only group-relative, <PROJECT>/ and absolute paths are supported", node.path)
	}

	rel, err := unescapeXcprojPath(node.path)
	if err != nil {
		return "", err
	}
	if strings.HasPrefix(rel, "/") {
		return filepath.Clean(rel), nil
	}
	parentDir := d.projDir
	if node.parent != nil {
		if parentDir, err = d.nodePath(node.parent); err != nil {
			return "", err
		}
	}

	return filepath.Join(parentDir, rel), nil
}

// resolveConfigFile treats the sibling's bare name as ours when no top-level entry has it or one of them is the sibling.
func (d *xcprojDoc) resolveConfigFile(ref hujson.ValueTrimmed) (string, bool, error) {
	resolved, err := d.resolveRef(ref)
	if errors.Is(err, errXcprojRefNotFound) || (errors.Is(err, errXcprojRefAmbiguous) && d.hasSiblingEntry()) {
		if s, ok := stringValue(ref); ok && s == paths.XcodeAppSiblingXCConfigFileName {
			return d.siblingPath, true, nil
		}
	}
	if err != nil {
		return "", false, err
	}

	return resolved, false, nil
}

func (d *xcprojDoc) hasSiblingEntry() bool {
	return slices.ContainsFunc(d.topLevel, func(n *fileNode) bool {
		p, err := d.nodePath(n)

		return n.kind == xcprojKindFileReference && err == nil && p == d.siblingPath
	})
}

func (d *xcprojDoc) resolveRef(ref hujson.ValueTrimmed) (string, error) {
	obj, ok := ref.(*hujson.Object)
	if !ok {
		return d.resolveFileRef(ref)
	}

	anchor := memberValue(obj, "anchor")
	if anchor == nil {
		return "", errors.New("reference has no anchor")
	}
	relPath := memberValue(obj, "relative-path")
	if relPath == nil {
		return d.resolveFileRef(anchor.Value)
	}
	dir, _, err := d.resolveTreeRef(anchor.Value)
	if err != nil {
		return "", err
	}
	components, err := parseNamePath(relPath.Value)
	if err != nil {
		return "", err
	}

	return joinNamePath(dir, components), nil
}

func (d *xcprojDoc) resolveFileRef(ref hujson.ValueTrimmed) (string, error) {
	resolved, node, err := d.resolveTreeRef(ref)
	if err != nil {
		return "", err
	}
	if node != nil && node.kind != xcprojKindFileReference {
		return "", fmt.Errorf("names a %s, not a file", node.kind)
	}

	return resolved, nil
}

// resolveTreeRef also returns the node the reference ends at, or nil when it continues into a folder.
func (d *xcprojDoc) resolveTreeRef(ref hujson.ValueTrimmed) (string, *fileNode, error) {
	if s, ok := stringValue(ref); ok && strings.HasPrefix(s, xcprojIDPrefix) {
		id := strings.TrimPrefix(s, xcprojIDPrefix)
		switch nodes := d.byID[id]; len(nodes) {
		case 0:
			return "", nil, fmt.Errorf("id %s: %w", id, errXcprojRefNotFound)
		case 1:
			resolved, err := d.nodePath(nodes[0])

			return resolved, nodes[0], err
		default:
			return "", nil, fmt.Errorf("id %s is used by more than one entry", id)
		}
	}

	components, err := parseNamePath(ref)
	if err != nil {
		return "", nil, err
	}
	node, rest, err := d.walk(components)
	if err != nil {
		return "", nil, err
	}
	dir, err := d.nodePath(node)
	if err != nil {
		return "", nil, err
	}
	if len(rest) > 0 {
		return joinNamePath(dir, rest), nil, nil
	}

	return dir, node, nil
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
				return nil, nil, fmt.Errorf("name %q %w", c.name, errXcprojRefAmbiguous)
			}
			match = candidate
		}
		if match == nil {
			return nil, nil, fmt.Errorf("%q: %w", c.name, errXcprojRefNotFound)
		}
		current = match
		if current.kind == "folder" {
			return current, components[i+1:], nil
		}
	}

	if current == nil {
		return nil, nil, errors.New("name path names no entry")
	}

	return current, nil, nil
}

func (d *xcprojDoc) ensureSiblingFileEntry() error {
	node, _, err := d.walk([]namePathComponent{{name: paths.XcodeAppSiblingXCConfigFileName}})
	switch {
	case errors.Is(err, errXcprojRefNotFound):
		entry := &hujson.Object{
			Members:    []hujson.ObjectMember{compactMember("path", hujson.String(paths.XcodeAppSiblingXCConfigFileName))},
			AfterExtra: hujson.Extra(" "),
		}
		d.insertElement(d.files, 0, d.filesIndent, entry)

		return nil
	case errors.Is(err, errXcprojRefAmbiguous):
		return fmt.Errorf("the files list has more than one top-level entry named %s: rename or remove all but one",
			paths.XcodeAppSiblingXCConfigFileName)
	case err == nil && node.kind == xcprojKindFileReference:
		if p, err := d.nodePath(node); err == nil && p == d.siblingPath {
			return nil
		}
	}

	return fmt.Errorf("the files list already has a top-level entry named %s that is not %s: rename or remove it",
		paths.XcodeAppSiblingXCConfigFileName, d.siblingPath)
}

func (d *xcprojDoc) attachSibling(cfg xcprojConfig) {
	obj := cfg.object()
	if obj == nil {
		cfg.elem.Value = siblingConfigObject(cfg.nameLit)

		return
	}

	at := memberIndex(obj, "name")
	insertMember(obj, at+1, memberLike(obj.Members[at], "file", hujson.String(paths.XcodeAppSiblingXCConfigFileName)))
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

	arr := &hujson.Array{}
	member := memberLike(layout, xcprojSpecializedConfigs, arr)
	d.appendElements(arr, member.Name.BeforeExtra, values)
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
	step := "  "
	before := root.Members[0].Name.BeforeExtra
	if i := bytes.LastIndexByte(before, '\n'); i >= 0 {
		if indent := before[i+1:]; len(indent) > 0 && len(bytes.Trim(indent, " \t")) == 0 {
			step = string(indent)
		}
	}

	return step, root.Members[len(root.Members)-1].Value.AfterExtra != nil
}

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
		return memberValue(obj, "file")
	}

	return nil
}

// readConfig accepts both encodings Xcode writes: a bare name, or an object with name and optional id / file.
func readConfig(elem *hujson.Value) (xcprojConfig, bool) {
	lit, _ := elem.Value.(hujson.Literal)
	if obj, isObj := elem.Value.(*hujson.Object); isObj {
		if v := memberValue(obj, "name"); v != nil {
			lit, _ = v.Value.(hujson.Literal)
		}
	}
	name, ok := stringValue(lit)
	if !ok {
		return xcprojConfig{}, false
	}

	return xcprojConfig{name: name, nameLit: lit, elem: elem}, true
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

func siblingConfigObject(nameLit hujson.Literal) *hujson.Object {
	return &hujson.Object{
		Members: []hujson.ObjectMember{
			compactMember("name", bytes.Clone(nameLit)),
			compactMember("file", hujson.String(paths.XcodeAppSiblingXCConfigFileName)),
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

type namePathComponent struct {
	name     string
	relative bool
}

func parseNamePath(v hujson.ValueTrimmed) ([]namePathComponent, error) {
	if s, ok := stringValue(v); ok {
		parts := strings.Split(s, "/")
		out := make([]namePathComponent, 0, len(parts))
		for _, part := range parts {
			out = append(out, namePathComponent{name: part, relative: part == "." || part == ".."})
		}

		return out, nil
	}

	arr, ok := v.(*hujson.Array)
	if !ok {
		return nil, fmt.Errorf("unsupported reference %s", packTrimmed(v))
	}
	out := make([]namePathComponent, 0, len(arr.Elements))
	for _, el := range arr.Elements {
		if s, ok := stringValue(el.Value); ok {
			out = append(out, namePathComponent{name: s, relative: s == "." || s == ".."})

			continue
		}
		obj, ok := el.Value.(*hujson.Object)
		if !ok {
			return nil, fmt.Errorf("unsupported name path component %s", packTrimmed(el.Value))
		}
		name, ok := stringMember(obj, "name")
		if !ok {
			return nil, fmt.Errorf("unsupported name path component %s", packTrimmed(el.Value))
		}
		out = append(out, namePathComponent{name: name})
	}

	return out, nil
}

func joinNamePath(dir string, components []namePathComponent) string {
	elems := make([]string, 0, len(components)+1)
	elems = append(elems, dir)
	for _, c := range components {
		elems = append(elems, c.name)
	}

	return filepath.Join(elems...)
}

// namedByMember: Xcode ignores a name on file references and folders, naming them by their path.
func namedByMember(kind string) bool {
	switch kind {
	case "group", "variant-group", "version-group":
		return true
	default:
		return false
	}
}

func defaultNodeName(p string) string {
	if strings.HasPrefix(p, "<") {
		if end := strings.Index(p, ">/"); end >= 0 {
			return lastPathComponent(p[end+2:])
		}

		return lastPathComponent(p)
	}
	name := lastPathComponent(p)
	if unescaped, err := unescapeXcprojPath(name); err == nil {
		return unescaped
	}

	return name
}

func lastPathComponent(p string) string {
	trimmed := strings.TrimRight(p, "/")
	if trimmed == "" {
		return p
	}

	return trimmed[strings.LastIndexByte(trimmed, '/')+1:]
}

// unescapeXcprojPath undoes the `\<` and `\\` escapes of a group-relative or absolute path.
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

func arrayOf(v *hujson.Value) (*hujson.Array, bool) {
	if v == nil {
		return nil, false
	}
	arr, ok := v.Value.(*hujson.Array)

	return arr, ok
}

func stringValue(v hujson.ValueTrimmed) (string, bool) {
	lit, ok := v.(hujson.Literal)
	if !ok || lit.Kind() != '"' {
		return "", false
	}

	return lit.String(), true
}

func stringMember(obj *hujson.Object, name string) (string, bool) {
	v := memberValue(obj, name)
	if v == nil {
		return "", false
	}

	return stringValue(v.Value)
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

func memberLike(layout hujson.ObjectMember, name string, v hujson.ValueTrimmed) hujson.ObjectMember {
	return hujson.ObjectMember{
		Name: hujson.Value{
			BeforeExtra: lineBreakAndIndent(layout.Name.BeforeExtra),
			Value:       hujson.String(name),
			AfterExtra:  bytes.Clone(layout.Name.AfterExtra),
		},
		Value: hujson.Value{BeforeExtra: bytes.Clone(layout.Value.BeforeExtra), Value: v},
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

// lineBreakAndIndent keeps the last line break of extra and the indentation after it, dropping any comment.
func lineBreakAndIndent(extra hujson.Extra) hujson.Extra {
	if i := bytes.LastIndexByte(extra, '\n'); i >= 0 {
		if i > 0 && extra[i-1] == '\r' {
			i--
		}
		extra = extra[i:]
	}
	if end := bytes.IndexFunc(extra, func(r rune) bool { return !unicode.IsSpace(r) }); end >= 0 {
		extra = extra[:end]
	}

	return bytes.Clone(extra)
}

func isBlank(extra hujson.Extra) bool {
	return len(bytes.TrimSpace(extra)) == 0
}

func packTrimmed(v hujson.ValueTrimmed) string {
	return string(hujson.Value{Value: v}.Pack())
}
