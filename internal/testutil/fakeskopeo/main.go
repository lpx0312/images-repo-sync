// fakeskopeo 是 skopeo 命令的测试替身,供各包测试通过
// config.AppConfig.SkopeoBin 指向它来模拟真实的镜像复制行为。
//
// 支持的命令与行为(与真实 skopeo 的输出契约保持一致):
//
//	skopeo --version                       → stdout 输出版本行
//	skopeo list-tags ... docker://R        → stdout 输出 {"Repository":..,"Tags":[..]}
//	skopeo inspect --format {{.Digest}} .. → stdout 输出 sha256:...
//	skopeo inspect --raw docker://R        → stdout 输出 manifest 原文(按引用关键字,见下)
//	skopeo copy ... docker://S docker://D  → 按引用中的关键字决定成败(见下)
//	skopeo delete docker://R              → 成功(faildelete 关键字时失败)
//	manifest-tool push from-spec F        → 读 F(YAML spec),按 spec 内容关键字决定成败(见下)
//
// 同一个二进制同时充当 skopeo 与 manifest-tool 的替身:config.AppConfig.ManifestToolBin
// 也可指向它,按子命令(copy / delete / inspect / push)区分角色。
//
// 若替身可执行文件旁存在同名加 .calls 后缀的文件(如 irs-fake-skopeo-123.exe.calls),
// 每次调用都会把参数追加记录为该文件里的一行 JSON {"args":[...]}(manifest-tool 的
// push 额外带 spec 原文);文件不存在则不记录。见 testutil.StartFakeCallLog。
//
// copy 的行为由源/目标引用中包含的关键字控制(任一命中即生效):
//
//	failcopy          → 失败,stderr 含 unauthorized(模拟认证失败)
//	noarch            → 失败,stderr 含 no image found in manifest list for architecture
//	preserveconflict  → 失败,stderr 含 Instructed to preserve digests
//	manifestunknown   → 失败,stderr 含 manifest unknown
//	slowcopy          → 睡 30s 模拟大镜像(测试取消;进程被 kill 后立即退出)
//	dualstream        → 成功,goroutine 并发写 stdout/stderr 各 200 行(测调用方双流回调串行化,配 -race)
//	longline          → 成功,先写一行 2MB 无换行(超调用方 bufio.Scanner 1MB 上限)再收尾(测缓冲上限与排空)
//	其余               → 成功,stdout/stderr 输出若干进度行
//
// list-tags 与 inspect(非 --raw)同样按引用关键字控制:
//
//	failtags    → list-tags 失败,stderr 含 unauthorized
//	badjson     → list-tags 输出非法 JSON(测解析错误分支)
//	failinspect → inspect 失败退出 1
//	varydigest  → inspect 按 ref 哈希输出可变 digest(测 digest 差异逻辑)
//
// inspect --raw 按引用关键字决定 manifest 的形状(测「AMD64+ARM64」的过滤分支):
//
//	dualindex   → manifest list:linux/amd64 + linux/arm64 + linux/ppc64le + unknown/unknown(证明清单)
//	amd64index  → manifest list:linux/amd64 + unknown/unknown(只命中一个平台)
//	arm64index  → manifest list:linux/arm64 + linux/s390x(只命中一个平台)
//	otherindex  → manifest list:linux/ppc64le + linux/s390x + windows/amd64(一个都不命中)
//	badraw      → 输出非法 JSON(测解析错误分支)
//	failraw     → inspect 命令失败退出 1
//	longerr     → inspect 命令失败,stderr 输出约 400 字符的长报错(根因标记在末尾,测截断)
//	其余         → 单平台镜像 manifest(没有 manifests 字段)
//
// manifest-tool push from-spec 按 spec 原文的关键字控制:failmerge → 失败退出 1,其余成功。
// skopeo delete 按 ref 关键字控制:faildelete → 失败(仓库不支持删除),missingtag → 失败
// 且 stderr 含 manifest unknown(tag 不存在),其余成功。
package main

import (
	"encoding/json"
	"fmt"
	"hash/fnv"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const fakeDigest = "sha256:faaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

// callLog 记录一次调用:参数,以及 manifest-tool push 的 spec 原文与 --docker-cfg 凭证文件
// 原文(如有;这些临时文件在调用结束后即被调用方删除,只能在此刻留档)。
type callLog struct {
	Args []string `json:"args"`
	Spec string   `json:"spec,omitempty"`
	Cfg  string   `json:"cfg,omitempty"`
}

func main() {
	args := os.Args[1:]
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "fake skopeo: 缺少参数")
		os.Exit(1)
	}
	// 在分派前记录,失败退出(os.Exit 会跳过 defer)的路径同样有记录。
	logCall(args)

	switch subcommand(args) {
	case "--version":
		fmt.Println("skopeo version 1.14.0-fake")
		return
	case "list-tags":
		repo := lastRef(args)
		switch {
		case strings.Contains(repo, "failtags"):
			fmt.Fprintln(os.Stderr, "unauthorized: authentication required")
			os.Exit(1)
		case strings.Contains(repo, "badjson"):
			fmt.Println("{invalid json")
			return
		}
		fmt.Printf("{\n    \"Repository\": %q,\n    \"Tags\": [\n        \"1.25\",\n        \"1.26\"\n    ]\n}\n", repo)
		return
	case "inspect":
		ref := lastRef(args)
		if hasFlag(args, "--raw") {
			inspectRaw(ref)
			return
		}
		switch {
		case strings.Contains(ref, "failinspect"):
			fmt.Fprintln(os.Stderr, "fake skopeo: inspect failed")
			os.Exit(1)
		case strings.Contains(ref, "varydigest"):
			h := fnv.New64a()
			_, _ = h.Write([]byte(ref))
			fmt.Printf("sha256:%016x%048x\n", h.Sum64(), 0)
			return
		}
		fmt.Println(fakeDigest)
		return
	case "copy":
		src, dst := copyRefs(args)
		joined := src + " " + dst
		hasPreserve := false
		for _, a := range args {
			if a == "--preserve-digests" {
				hasPreserve = true
			}
		}
		fmt.Fprintf(os.Stderr, "Getting image list signatures\n")
		switch {
		case strings.Contains(joined, "slowcopy"):
			fmt.Fprintf(os.Stderr, "Copying blob ... (slow)\n")
			time.Sleep(30 * time.Second)
			fmt.Fprintf(os.Stderr, "unexpected exit\n")
			os.Exit(1)
		case strings.Contains(joined, "failcopy"):
			fmt.Fprintf(os.Stderr, "unauthorized: authentication required\n")
			os.Exit(1)
		case strings.Contains(joined, "noarch"):
			fmt.Fprintf(os.Stderr, "no image found in manifest list for architecture: amd64, variant \"\"\n")
			os.Exit(1)
		case strings.Contains(joined, "preserveconflict"):
			fmt.Fprintf(os.Stderr, "Instructed to preserve digests, but the requested transformation would change the digest\n")
			os.Exit(1)
		case strings.Contains(joined, "conflictonce") && hasPreserve:
			// 仅在带 --preserve-digests 时失败;去掉该参数重试则成功(模拟 SWR 场景)。
			fmt.Fprintf(os.Stderr, "Instructed to preserve digests, but the requested transformation would change the digest\n")
			os.Exit(1)
		case strings.Contains(joined, "manifestunknown"):
			fmt.Fprintf(os.Stderr, "manifest unknown\n")
			os.Exit(1)
		case strings.Contains(joined, "dualstream"):
			// 并发写 stdout 与 stderr,驱动调用方双流回调的并发(配合 -race 检测串行化)。
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				for i := 0; i < 200; i++ {
					fmt.Printf("stdout line %d\n", i)
				}
			}()
			go func() {
				defer wg.Done()
				for i := 0; i < 200; i++ {
					fmt.Fprintf(os.Stderr, "stderr line %d\n", i)
				}
			}()
			wg.Wait()
			return
		case strings.Contains(joined, "longline"):
			// 单行 2MB 无换行,超过调用方 bufio.Scanner 的 1MB 缓冲上限;随后继续收尾输出,
			// 验证调用方在 ErrTooLong 后是否继续排空管道(否则本进程会阻塞在满管道上)。
			fmt.Fprintf(os.Stderr, "%s", strings.Repeat("x", 2*1024*1024))
			fmt.Fprintln(os.Stderr, "Writing manifest to image destination")
			return
		}
		fmt.Fprintf(os.Stderr, "Copying blob sha256:aaaa done\n")
		fmt.Fprintf(os.Stderr, "Writing manifest to image destination\n")
		fmt.Println("Storing signatures")
		return
	case "delete":
		switch {
		case strings.Contains(lastRef(args), "faildelete"):
			fmt.Fprintln(os.Stderr, "unsupported: deleting tags is disabled")
			os.Exit(1)
		case strings.Contains(lastRef(args), "missingtag"):
			// 模拟 tag 本就不存在:非零退出,stderr 含 OCI 错误码。
			fmt.Fprintln(os.Stderr, `time="..." level=fatal msg="attempting delete endpoint: manifest unknown")`)
			os.Exit(1)
		}
		return
	case "push":
		// manifest-tool push from-spec <file>:全局 flag(--docker-cfg 等)在 push 之前。
		i := subcommandIndex(args)
		if i+2 != len(args)-1 || args[i+1] != "from-spec" {
			fmt.Fprintf(os.Stderr, "fake manifest-tool: 不支持的参数 %v", args)
			os.Exit(1)
		}
		specRaw, err := os.ReadFile(args[len(args)-1])
		if err != nil {
			fmt.Fprintf(os.Stderr, "manifest-tool failed with error: cannot read file %q: %v", args[len(args)-1], err)
			os.Exit(1)
		}
		specText := string(specRaw)
		if strings.Contains(specText, "failmerge") {
			fmt.Fprintln(os.Stderr, "manifest-tool failed with error: failed to push image: pushing image failed: unauthorized: authentication required")
			os.Exit(1)
		}
		fmt.Printf("Digest: sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb 1234\n")
		return
	}
	fmt.Fprintf(os.Stderr, "fake skopeo: 不支持的命令 %q", subcommand(args))
	os.Exit(1)
}

// inspectRaw 输出 skopeo inspect --raw 的 manifest 原文,形状由引用关键字决定。
func inspectRaw(ref string) {
	entry := func(osName, arch string) string {
		return fmt.Sprintf(`{"digest":"sha256:1111111111111111111111111111111111111111111111111111111111111111","size":1234,"platform":{"architecture":%q,"os":%q}}`, arch, osName)
	}
	index := func(entries ...string) string {
		return `{"schemaVersion":2,"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[` + strings.Join(entries, ",") + `]}`
	}
	var out string
	switch {
	case strings.Contains(ref, "failraw"):
		fmt.Fprintln(os.Stderr, "fake skopeo: raw inspect failed")
		os.Exit(1)
	case strings.Contains(ref, "longerr"):
		// 约 400 字符的长报错,根因标记在末尾:用于验证调用方没有把 stderr 截断在 200 字节处。
		fmt.Fprintln(os.Stderr, strings.Repeat("x", 380)+" ROOT_CAUSE=EOF")
		os.Exit(1)
	case strings.Contains(ref, "badraw"):
		fmt.Println("{not json")
		return
	case strings.Contains(ref, "dualindex"):
		out = index(entry("linux", "amd64"), entry("unknown", "unknown"), entry("linux", "ppc64le"), entry("linux", "arm64"))
	case strings.Contains(ref, "amd64index"):
		out = index(entry("unknown", "unknown"), entry("linux", "amd64"))
	case strings.Contains(ref, "arm64index"):
		out = index(entry("linux", "s390x"), entry("linux", "arm64"))
	case strings.Contains(ref, "otherindex"):
		out = index(entry("linux", "ppc64le"), entry("windows", "amd64"), entry("linux", "s390x"))
	default:
		// 单平台镜像 manifest:没有 manifests 字段。
		out = `{"schemaVersion":2,"mediaType":"application/vnd.docker.distribution.manifest.v2+json","config":{"mediaType":"application/vnd.docker.container.image.v1+json","size":1234,"digest":"sha256:2222222222222222222222222222222222222222222222222222222222222222"},"layers":[]}`
	}
	fmt.Println(out)
}

// logCall 把本次调用的参数追加到调用日志(替身旁的 <自身路径>.calls;文件不存在则忽略)。
// manifest-tool 的 push from-spec <file> 额外把 spec 原文记入,便于断言合并内容。
func logCall(args []string) {
	path := callLogPath()
	if path == "" {
		return
	}
	if _, err := os.Stat(path); err != nil {
		return
	}
	c := callLog{Args: args}
	for _, a := range args {
		if path := strings.TrimPrefix(a, "--docker-cfg="); path != a {
			if raw, err := os.ReadFile(path); err == nil {
				c.Cfg = string(raw)
			}
		}
	}
	if subcommand(args) == "push" && len(args) >= 2 && args[len(args)-2] == "from-spec" {
		if raw, err := os.ReadFile(args[len(args)-1]); err == nil {
			c.Spec = string(raw)
		}
	}
	line, err := json.Marshal(c)
	if err != nil {
		return
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(line, '\n'))
}

// callLogPath 返回调用日志路径(替身可执行文件旁,同名加 .calls 后缀)。
func callLogPath() string {
	self, err := os.Executable()
	if err != nil {
		return ""
	}
	return filepath.Join(filepath.Dir(self), filepath.Base(self)+".calls")
}

// hasFlag 判断参数里是否有指定的精确 flag(如 --raw)。
func hasFlag(args []string, flag string) bool {
	for _, a := range args {
		if a == flag {
			return true
		}
	}
	return false
}

// subcommand 返回第一个非 flag 参数(--override-arch 等全局 flag 可能在子命令之前)。
func subcommand(args []string) string {
	return args[subcommandIndex(args)]
}

// subcommandIndex 返回第一个非 flag 参数的下标;全是 flag 时为 0(--version 之类)。
func subcommandIndex(args []string) int {
	for i, a := range args {
		if !strings.HasPrefix(a, "-") {
			return i
		}
	}
	return 0
}

// lastRef 返回最后一个 docker:// 引用(去前缀)。
func lastRef(args []string) string {
	for i := len(args) - 1; i >= 0; i-- {
		if strings.HasPrefix(args[i], "docker://") {
			return strings.TrimPrefix(args[i], "docker://")
		}
	}
	return ""
}

// copyRefs 返回 copy 命令的源与目标引用。
func copyRefs(args []string) (src, dst string) {
	var refs []string
	for _, a := range args {
		if strings.HasPrefix(a, "docker://") {
			refs = append(refs, strings.TrimPrefix(a, "docker://"))
		}
	}
	if len(refs) >= 1 {
		src = refs[0]
	}
	if len(refs) >= 2 {
		dst = refs[1]
	}
	return src, dst
}
