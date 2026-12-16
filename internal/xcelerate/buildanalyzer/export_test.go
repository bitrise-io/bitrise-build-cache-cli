//go:build unit

package buildanalyzer

func WithLLBuildKey(task Task, key string) Task {
	task.llbuildKey = key

	return task
}
