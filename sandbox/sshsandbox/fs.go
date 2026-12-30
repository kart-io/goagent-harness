package sshsandbox

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/kart-io/goagent-harness/sandbox"
	"github.com/kart-io/goagent/harness/env"
)

// fileSystem 用远端命令实现文件操作。这些命令不进沙箱，路径边界在这里检查：每次操作都解析真实路径，符号链接逃不出工作区。
// 检查和操作之间的竞争仍然存在，运行中的命令可能在间隙里替换路径。
type fileSystem struct {
	client    *client
	root      string
	lock      string
	protected []string
}

// WithProtectedNames 实现 sandbox.MutationProtector。
func (f *fileSystem) WithProtectedNames(names ...string) env.FileSystem {
	guarded := *f
	guarded.protected = append(slices.Clone(f.protected), names...)
	return &guarded
}

func (f *fileSystem) Resolve(p string) (string, error) {
	return f.ResolveContext(context.Background(), p)
}

// 目标还不存在时解析最深的已存在祖先，否则 a/link/new 会绕过 a/link 指向外部的检查。悬空链接一律拒绝，否则写入会跟随它。
// 真实路径以 NUL 结尾，后面接不存在的部分；命令替换会吞掉末尾换行，不能用来传路径。
const resolveScript = `p=$1
while [ ! -e "$p" ] && [ ! -L "$p" ]; do p=${p%/*}; [ -n "$p" ] || p=/; done
[ -e "$p" ] || { echo "dangling symlink" >&2; exit 1; }
readlink -fz -- "$p" || exit 1
printf '%s' "${1#"$p"}"
`

// run 固定用 C locale：notFound 要识别英文的错误文本。
func (f *fileSystem) run(ctx context.Context, stdin []byte, argv ...string) (stdout, stderr []byte, code int, err error) {
	return f.client.run(ctx, joinShell(append([]string{"env", "LC_ALL=C"}, argv...)...), stdin, false)
}

// relative 返回整理过的相对路径，只做文本检查，不解析链接。
func (f *fileSystem) relative(p string) (string, error) {
	if strings.ContainsRune(p, 0) {
		return "", fmt.Errorf("%w: 路径含 NUL", fs.ErrInvalid)
	}
	if p == f.root {
		p = "."
	} else if strings.HasPrefix(p, f.root+"/") {
		p = strings.TrimPrefix(p, f.root+"/")
	}
	clean := path.Clean(p)
	if path.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", env.ErrOutsideWorkspace
	}
	return clean, nil
}

// ResolveContext 实现 sandbox.ContextResolver，返回解析链接之后的相对路径。
func (f *fileSystem) ResolveContext(ctx context.Context, p string) (string, error) {
	clean, err := f.relative(p)
	if err != nil {
		return "", err
	}
	stdout, stderr, code, err := f.run(ctx, nil, "sh", "-c", resolveScript, "sh", path.Join(f.root, clean))
	if err != nil {
		return "", err
	}
	// 链接的目标解析不了时没有输出，同样不能当作在工作区内。
	if code != 0 {
		return "", fmt.Errorf("%w: %s", env.ErrOutsideWorkspace, stderr)
	}
	existing, missing, ok := strings.Cut(string(stdout), "\x00")
	if !ok {
		return "", fmt.Errorf("无效的路径解析输出: %q", stdout)
	}
	real := existing + missing
	if real == f.root {
		return ".", nil
	}
	if !strings.HasPrefix(real, f.root+"/") {
		return "", env.ErrOutsideWorkspace
	}
	return strings.TrimPrefix(real, f.root+"/"), nil
}

func (f *fileSystem) abs(ctx context.Context, p string) (string, error) {
	real, err := f.ResolveContext(ctx, p)
	if err != nil {
		return "", err
	}
	return path.Join(f.root, real), nil
}

// checkProtected 对传入路径和真实路径都检查：别名指向受保护目录，或受保护名称本身是链接，都不能绕过。
func (f *fileSystem) checkProtected(paths ...string) error {
	for _, p := range paths {
		for _, part := range strings.Split(p, "/") {
			if slices.Contains(f.protected, part) {
				return fmt.Errorf("%w: %s 受保护", sandbox.ErrDenied, p)
			}
		}
	}
	return nil
}

func notFound(stderr []byte) bool { return bytes.Contains(stderr, []byte("No such file")) }

func (f *fileSystem) info(rel string, size, rawMode string, modified string) (env.Info, error) {
	bytesize, err := strconv.ParseInt(size, 10, 64)
	if err != nil {
		return env.Info{}, err
	}
	raw, err := strconv.ParseUint(rawMode, 16, 32)
	if err != nil {
		return env.Info{}, err
	}
	seconds, err := strconv.ParseInt(modified, 10, 64)
	if err != nil {
		return env.Info{}, err
	}
	mode := fs.FileMode(raw & 0o777)
	switch raw & 0o170000 {
	case 0o040000:
		mode |= fs.ModeDir
	case 0o120000:
		mode |= fs.ModeSymlink
	case 0o010000:
		mode |= fs.ModeNamedPipe
	case 0o140000:
		mode |= fs.ModeSocket
	case 0o060000:
		mode |= fs.ModeDevice
	case 0o020000:
		mode |= fs.ModeDevice | fs.ModeCharDevice
	}
	if raw&0o4000 != 0 {
		mode |= fs.ModeSetuid
	}
	if raw&0o2000 != 0 {
		mode |= fs.ModeSetgid
	}
	if raw&0o1000 != 0 {
		mode |= fs.ModeSticky
	}
	return env.Info{Path: rel, Size: bytesize, Mode: mode, ModTime: time.Unix(seconds, 0)}, nil
}

// 记录以 NUL 分隔，文件名可以包含换行，也不能伪造别的条目。
const statFormat = `%s|%f|%Y|%n\0`

func (f *fileSystem) parse(record string) (env.Info, error) {
	fields := strings.SplitN(record, "|", 4)
	if len(fields) != 4 {
		return env.Info{}, fmt.Errorf("无效的 stat 输出: %q", record)
	}
	name := fields[3]
	rel := "."
	if name != f.root {
		if !strings.HasPrefix(name, f.root+"/") {
			return env.Info{}, env.ErrOutsideWorkspace
		}
		rel = strings.TrimPrefix(name, f.root+"/")
	}
	return f.info(rel, fields[0], fields[1], fields[2])
}

func (f *fileSystem) Stat(ctx context.Context, p string) (env.Info, error) {
	target, err := f.abs(ctx, p)
	if err != nil {
		return env.Info{}, err
	}
	stdout, stderr, code, err := f.run(ctx, nil, "stat", "-L", "--printf="+statFormat, target)
	if err != nil {
		return env.Info{}, err
	}
	if code != 0 {
		if notFound(stderr) {
			return env.Info{}, fs.ErrNotExist
		}
		return env.Info{}, fmt.Errorf("stat: %s", stderr)
	}
	return f.parse(strings.TrimSuffix(string(stdout), "\x00"))
}

func versionOf(data []byte) env.Version {
	sum := sha256.Sum256(data)
	return env.Version(hex.EncodeToString(sum[:]))
}

// maxReadBytes 限制单次读取：内容整个放在宿主内存里。
const maxReadBytes = 256 << 20

const (
	readDirectoryRC  = 21
	readIrregularRC  = 22
	readTooLargeRC   = 23
	writeExistsRC    = 17
	writeStaleRC     = 18
	writeTruncatedRC = 19
	walkMissingRC    = 24
	walkDeniedRC     = 25
)

// 只读普通文件：打开没有写入方的 FIFO 会一直卡住，占住会话名额。多读一个字节，用来发现检查之后又变大的文件。
const readScript = `if [ -d "$1" ]; then exit 21; fi
if [ -e "$1" ] && [ ! -f "$1" ]; then exit 22; fi
size=$(stat -c %s "$1") || exit 1
if [ "$size" -gt "$2" ]; then exit 23; fi
exec head -c "$(($2 + 1))" "$1"
`

func (f *fileSystem) ReadFile(ctx context.Context, p string) ([]byte, env.Version, error) {
	target, err := f.abs(ctx, p)
	if err != nil {
		return nil, "", err
	}
	stdout, stderr, code, err := f.run(ctx, nil, "sh", "-c", readScript, "read", target, strconv.Itoa(maxReadBytes))
	if err != nil {
		return nil, "", err
	}
	switch {
	case code == readTooLargeRC || len(stdout) > maxReadBytes:
		return nil, "", fmt.Errorf("read: %s exceeds the %d-byte read limit", p, maxReadBytes)
	case code == 0:
		return stdout, versionOf(stdout), nil
	case code == readDirectoryRC:
		return nil, "", fmt.Errorf("read: %s is a directory", p)
	case code == readIrregularRC:
		return nil, "", fmt.Errorf("read: %s is not a regular file", p)
	case notFound(stderr):
		return nil, "", fs.ErrNotExist
	}
	return nil, "", fmt.Errorf("read: %s", stderr)
}

// 取消和断线在远端表现为 stdin 提前结束，与正常结束无法区分，所以替换之前要核对收到的长度。
// 替换前同步内容、替换后同步目录，已报告成功的写入在远端掉电后仍在。
// sha256sum 从 stdin 读：文件名含换行或反斜杠时，它会在摘要前加转义符。
const writeScript = `set -e
mkdir -p "${1%/*}"
tmp=$(mktemp "$1.XXXXXX")
trap 'rm -f "$tmp"' EXIT
trap 'exit 1' HUP INT TERM PIPE
cat > "$tmp"
if [ "$(stat -c %s "$tmp")" != "$6" ]; then echo "incomplete input" >&2; exit 19; fi
sync "$tmp"
exec 9>"$5"
flock 9
if [ "$2" = 1 ] && { [ -e "$1" ] || [ -L "$1" ]; }; then exit 17; fi
if [ -d "$1" ]; then exit 21; fi
if [ -e "$1" ] && [ ! -f "$1" ]; then exit 22; fi
if [ -n "$3" ]; then
  current=$({ sha256sum <"$1"; } 2>/dev/null | cut -d' ' -f1)
  if [ "$current" != "$3" ]; then exit 18; fi
fi
if [ -n "$4" ]; then chmod "$4" "$tmp"; elif [ -e "$1" ]; then chmod "$(stat -c %a "$1")" "$tmp"; else chmod 644 "$tmp"; fi
mv -T "$tmp" "$1"
trap - EXIT
sync "${1%/*}"
`

// 删除后同步所在目录，与写入一样在掉电后仍然有效。
const removeScript = `rm -r "$1" && sync "${1%/*}"`

func (f *fileSystem) WriteFile(ctx context.Context, p string, data []byte, intent env.WriteIntent) (env.Version, error) {
	clean, err := f.relative(p)
	if err != nil {
		return "", err
	}
	real, err := f.ResolveContext(ctx, p)
	if err != nil {
		return "", err
	}
	if err := f.checkProtected(clean, real); err != nil {
		return "", err
	}
	// 临时文件建在目标旁边，写根目录会把它放到工作区外。
	if real == "." {
		return "", fmt.Errorf("write: %s is a directory", p)
	}
	create, perm := "0", ""
	if intent.CreateIfAbsent {
		create = "1"
	}
	if intent.Perm != 0 {
		perm = strconv.FormatUint(uint64(intent.Perm.Perm()), 8)
	}
	_, stderr, code, err := f.run(ctx, data, "sh", "-c", writeScript, "write", path.Join(f.root, real), create, string(intent.IfVersion), perm, f.lock, strconv.Itoa(len(data)))
	if err != nil {
		return "", err
	}
	switch code {
	case 0:
		return versionOf(data), nil
	case writeExistsRC:
		return "", env.ErrExists
	case writeStaleRC:
		return "", env.ErrStale
	case writeTruncatedRC:
		return "", fmt.Errorf("write: 远端没有收到完整内容，%s 未改动", p)
	case readDirectoryRC:
		return "", fmt.Errorf("write: %s is a directory", p)
	case readIrregularRC:
		return "", fmt.Errorf("write: %s is not a regular file", p)
	}
	return "", fmt.Errorf("write: %s", stderr)
}

// Remove 删除条目本身：最后一段是链接时删除链接，不跟随它。
func (f *fileSystem) Remove(ctx context.Context, p string) error {
	clean, err := f.relative(p)
	if err != nil {
		return err
	}
	if clean == "." {
		return fmt.Errorf("%w: 不能删除工作区根目录", sandbox.ErrDenied)
	}
	parent, err := f.ResolveContext(ctx, path.Dir(clean))
	if err != nil {
		return err
	}
	real := path.Join(parent, path.Base(clean))
	if err := f.checkProtected(clean, real); err != nil {
		return err
	}
	_, stderr, code, err := f.run(ctx, nil, "sh", "-c", removeScript, "remove", path.Join(f.root, real))
	if err != nil {
		return err
	}
	if code != 0 {
		if notFound(stderr) {
			return fs.ErrNotExist
		}
		return fmt.Errorf("remove: %s", stderr)
	}
	return nil
}

// 起点读不了要报错。它下面读不了或遍历途中消失的条目跳过，与本地实现一致；这时 find 的退出码是 1。
const walkScript = `[ -e "$1" ] || exit 24
if [ -d "$1" ] && { [ ! -r "$1" ] || [ ! -x "$1" ]; }; then exit 25; fi
exec find "$1" -exec stat "--printf=$2" {} +
`

func (f *fileSystem) Walk(ctx context.Context, p string, fn func(env.Info) error) error {
	target, err := f.abs(ctx, p)
	if err != nil {
		return err
	}
	stdout, stderr, code, err := f.run(ctx, nil, "sh", "-c", walkScript, "walk", target, statFormat)
	if err != nil {
		return err
	}
	switch {
	case code == walkMissingRC:
		return fs.ErrNotExist
	case code == walkDeniedRC:
		return fmt.Errorf("walk: %s: %w", p, fs.ErrPermission)
	case code > 1 || len(stdout) == 0:
		return fmt.Errorf("walk: 退出码 %d: %s", code, stderr)
	}
	var infos []env.Info
	for _, record := range strings.Split(strings.TrimSuffix(string(stdout), "\x00"), "\x00") {
		info, err := f.parse(record)
		if err != nil {
			return err
		}
		infos = append(infos, info)
	}
	// 按路径段排序，子树才是连续的：直接比较字符串时，“a-b”会排在“a”和“a/x”之间。
	slices.SortFunc(infos, func(a, b env.Info) int { return strings.Compare(walkKey(a.Path), walkKey(b.Path)) })
	skipped := ""
	for _, info := range infos {
		if skipped != "" && strings.HasPrefix(info.Path, skipped+"/") {
			continue
		}
		switch err := fn(info); {
		case errors.Is(err, fs.SkipAll):
			return nil
		case errors.Is(err, fs.SkipDir):
			// 与 fs.WalkDir 相同：对文件返回 SkipDir 时，跳过所在目录余下的条目。
			skipped = info.Path
			if !info.Mode.IsDir() {
				skipped = path.Dir(info.Path)
			}
			if skipped == "." {
				return nil
			}
		case err != nil:
			return err
		}
	}
	return nil
}

func walkKey(p string) string {
	if p == "." {
		return ""
	}
	return strings.ReplaceAll(p, "/", "\x00")
}
