package coding

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/kart-io/goagent/harness/env"
)

// ChangeJournal 持久化经写入类工具改动过的文件清单，使进程重启后 Workspace.Changes
// 仍能报告这些改动，结束前验证等依赖改动记录的门禁不会因重启而跳过。
// 日志由宿主创建并拥有；框架不隐式创建默认存储。
//
// 日志只记录路径与是否新建，不保存原始内容：重启后这些文件不能再经 Revert 恢复。
type ChangeJournal interface {
	// Load 返回上次保存的改动清单；没有记录时返回空。
	Load(ctx context.Context) ([]env.Change, error)
	// Save 整体替换改动清单。
	Save(ctx context.Context, changes []env.Change) error
}

// FileChangeJournal 把改动清单以 JSON 存在 Path。写入先落临时文件再原子改名；清单为空时删除文件。
// 一个 Path 只对应一个 Workspace，不要让多个工作区共用。
type FileChangeJournal struct{ Path string }

type journalFile struct {
	Version int          `json:"version"`
	Changes []env.Change `json:"changes"`
}

// Load 读取清单；文件不存在时返回空。
func (j FileChangeJournal) Load(context.Context) ([]env.Change, error) {
	data, err := os.ReadFile(j.Path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var f journalFile
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("change journal %s: %w", j.Path, err)
	}
	if f.Version != 1 {
		return nil, fmt.Errorf("change journal %s: unsupported version %d", j.Path, f.Version)
	}
	return f.Changes, nil
}

// Save 原子替换清单。
func (j FileChangeJournal) Save(_ context.Context, changes []env.Change) error {
	if len(changes) == 0 {
		if err := os.Remove(j.Path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	data, err := json.Marshal(journalFile{Version: 1, Changes: changes})
	if err != nil {
		return err
	}
	dir := filepath.Dir(j.Path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(j.Path)+".tmp-*")
	if err != nil {
		return err
	}
	_, werr := tmp.Write(data)
	serr := tmp.Sync()
	cerr := tmp.Close()
	if err := errors.Join(werr, serr, cerr); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	if err := os.Rename(tmp.Name(), j.Path); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	return nil
}
