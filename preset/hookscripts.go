package preset

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// 钩子脚本是工作区文件，Agent 可以改写，而钩子在沙箱外执行。Build 时记下命令直接执行的工作区脚本的内容摘要：
// 摘要随组件配置进入授权摘要，每次执行前再核对，不一致时不执行。

// hookLaunchers 启动后面的词所指的程序或脚本。
var hookLaunchers = []string{
	"env", "exec", "command", "nohup", "time", "timeout", "nice", "sudo", "uv", "poetry", "run", "npx", "bunx", "tsx",
	"sh", "bash", "zsh", "dash", "ksh", "source", ".", "python", "python3", "node", "deno", "bun", "ruby", "perl", "php",
}

var (
	hookAssignment = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)
	hookDuration   = regexp.MustCompile(`^[0-9.]+[smhd]?$`)
	hookProjectDir = regexp.MustCompile(`\$\{CLAUDE_PROJECT_DIR\}|\$CLAUDE_PROJECT_DIR\b|\$\{PWD\}|\$PWD\b`)
	hookPreload    = []string{"-r", "--require", "--import"}
	hookShells     = []string{"sh", "bash", "zsh", "dash", "ksh"}
)

// hookScripts 返回命令直接执行的工作区脚本（绝对路径）：命令位置上带路径的程序，以及解释器后的第一个脚本参数。
// 数据参数与重定向目标不算；脚本内部再引用的文件、make 与 npm run 等按项目内容执行的命令识别不了。
func hookScripts(root, command string) []string {
	if root == "" {
		return nil
	}
	var out []string
	dir := root
	add := func(word string) {
		path := word
		if !filepath.IsAbs(path) {
			path = filepath.Join(dir, path)
		}
		// Host.Root 已规范化，命令里的绝对路径可能经符号链接书写。
		if parent, err := filepath.EvalSymlinks(filepath.Dir(path)); err == nil {
			path = filepath.Join(parent, filepath.Base(path))
		}
		rel, err := filepath.Rel(root, path)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || strings.ContainsAny(word, "$`*?") {
			return
		}
		out = append(out, filepath.Clean(path))
	}
	for _, words := range shellCommands(hookProjectDir.ReplaceAllLiteralString(command, root)) {
		launched, shell := false, false
	scan:
		for i := 0; i < len(words); i++ {
			word := words[i]
			switch {
			case word == "" || hookAssignment.MatchString(word) || slices.Contains([]string{"if", "then", "else", "elif", "while", "until", "do", "!", "{"}, word):
			case word == "cd" && !launched:
				if i+1 < len(words) {
					if dir = words[i+1]; !filepath.IsAbs(dir) {
						dir = filepath.Join(root, dir)
					}
				}
				break scan
			case launched && slices.Contains(hookPreload, word) && i+1 < len(words):
				i++
				add(words[i])
			case launched && strings.HasPrefix(word, "-"):
				// 内联代码与模块没有脚本文件；shell 的内联代码本身是命令。
				if shell && strings.HasSuffix(word, "c") && !strings.HasPrefix(word, "--") {
					if i+1 < len(words) {
						out = append(out, hookScripts(root, words[i+1])...)
					}
					break scan
				}
				if word == "-c" || word == "-e" || word == "-m" {
					break scan
				}
			case launched && hookDuration.MatchString(word):
			case slices.Contains(hookLaunchers, filepath.Base(word)):
				if strings.Contains(word, "/") {
					add(word)
				}
				launched, shell = true, slices.Contains(hookShells, filepath.Base(word))
			default:
				if launched || strings.Contains(word, "/") {
					add(word)
				}
				// 选项可能带值（如 bash -o pipefail x.sh）：不是现有文件时继续找。
				if !launched || i == 0 || !strings.HasPrefix(words[i-1], "-") || isFile(filepath.Join(dir, word)) || isFile(word) {
					break scan
				}
			}
		}
	}
	return out
}

func isFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

// shellCommands 把命令行按未加引号的控制符拆成简单命令，再拆成去掉引号的词，并去掉重定向。
func shellCommands(command string) [][]string {
	var out [][]string
	var words []string
	var word strings.Builder
	inWord, redirect := false, false
	flush := func() {
		if inWord && !redirect {
			words = append(words, word.String())
		}
		if inWord {
			redirect = false
		}
		word.Reset()
		inWord = false
	}
	end := func() {
		flush()
		redirect = false
		if len(words) > 0 {
			out = append(out, words)
		}
		words = nil
	}
	var quote rune
	escaped := false
	for _, c := range command {
		switch {
		case escaped:
			word.WriteRune(c)
			inWord, escaped = true, false
		case c == '\\' && quote != '\'':
			escaped = true
		case quote != 0:
			if c == quote {
				quote = 0
			} else {
				word.WriteRune(c)
			}
		case c == '\'' || c == '"':
			quote, inWord = c, true
		case c == ' ' || c == '\t':
			flush()
		case c == '&' && redirect && !inWord: // 2>&1
		case c == '>' || c == '<':
			// 紧贴的数字是文件描述符，不是参数。
			if hookDuration.MatchString(word.String()) {
				word.Reset()
				inWord = false
			}
			flush()
			redirect = true
		case strings.ContainsRune(";|&()\n`", c):
			end()
		default:
			word.WriteRune(c)
			inWord = true
		}
	}
	end()
	return out
}

// scriptDigest 返回脚本内容的 SHA-256；不存在时为空串，之后出现也算变化。
func scriptDigest(path string) (string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if info, serr := os.Stat(path); serr == nil && info.IsDir() {
		return "dir", nil
	}
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

func pinHookScripts(root string, commands []string) (map[string]string, error) {
	var pins map[string]string
	for _, command := range commands {
		for _, path := range hookScripts(root, command) {
			digest, err := scriptDigest(path)
			if err != nil {
				return nil, fmt.Errorf("钩子脚本: %w", err)
			}
			if pins == nil {
				pins = map[string]string{}
			}
			pins[path] = digest
		}
	}
	return pins, nil
}

// changedScript 返回命令中内容与 Build 时不同的脚本。
func (r *hookRunner) changedScript(command string) (string, bool) {
	for _, path := range hookScripts(r.root, command) {
		want, pinned := r.scripts[path]
		if got, err := scriptDigest(path); err != nil || !pinned || got != want {
			return path, true
		}
	}
	return "", false
}
