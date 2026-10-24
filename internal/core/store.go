package core

import (
	"encoding/json"
	"os"
	"path/filepath"
)

// 任务列表持久化。和设置一样：坏文件退回空列表。

func tasksPath() (string, bool) {
	dir, ok := AppDir()
	return filepath.Join(dir, "tasks.json"), ok
}

func LoadTasks() []Task {
	path, ok := tasksPath()
	if !ok {
		return nil
	}
	text, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var tasks []Task
	if json.Unmarshal(text, &tasks) != nil {
		return nil
	}
	return tasks
}

func SaveTasks(tasks []Task) {
	path, ok := tasksPath()
	if !ok {
		return
	}
	if tasks == nil {
		tasks = []Task{}
	}
	text, err := json.MarshalIndent(tasks, "", "  ")
	if err != nil {
		return
	}
	_ = AtomicWrite(path, text)
}
