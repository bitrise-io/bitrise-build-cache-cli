//go:build unit

package buildanalyzer

// WithLLBuildKey sets task's llbuild key and scope as ReadReport does for a section that names key.
func WithLLBuildKey(task Task, key string) Task {
	task.llbuildKey = key
	task.scope = keyScope(key, stripInTargetSuffix(task.Key))

	return task
}
