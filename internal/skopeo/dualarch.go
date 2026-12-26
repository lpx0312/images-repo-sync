package skopeo

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"gopkg.in/yaml.v3"

	"images-repo-sync/internal/config"
)

// 「AMD64+ARM64」模式:只保留源 manifest list 里的 linux/amd64 与 linux/arm64 两个平台,
// 其余平台(386 / arm v6,v7 / ppc64le / s390x / riscv64 / windows / attestation 等)一律丢弃。
//
// skopeo copy 只有「单架构(--override-arch)」与「全部(--all)」两种粒度,无法按白名单过滤,
// 因此参照 acr-images-sync-action 的做法分步完成:
//  1. skopeo inspect --raw 读源 manifest,统计白名单平台的命中情况;
//  2. 每个命中的平台 skopeo copy 到目标仓库的临时 tag(<目标 tag>-<arch>-tmp);
//  3. manifest-tool 把各临时 tag 合并成 manifest list 推到目标 tag。
//
// 临时 tag 在成功后被保留(见 copyDualArch 第 5 步的说明),只在失败时尽力清理。
// 源不是 manifest list(单平台镜像),或 list 里只命中一个平台时无需合并,直接按单架构复制。

// dualArchPlatforms 是「AMD64+ARM64」保留的平台白名单(仅 Linux),顺序即复制顺序。
var dualArchPlatforms = []platform{{"linux", "amd64"}, {"linux", "arm64"}}

// maxTagLen 是 Docker tag 的长度上限(128 字符),临时 tag 超长会被仓库拒收。
const maxTagLen = 128

// platform 是 manifest list 条目的 os/arch 组合。
type platform struct {
	OS   string `yaml:"os"`
	Arch string `yaml:"architecture"`
}

func (p platform) String() string { return p.OS + "/" + p.Arch }

// lineEmitter 输出一条过程日志。
type lineEmitter func(format string, a ...any)

// copyDualArch 实现「仅 AMD64+ARM64」模式,过程日志经 handler 实时回调。
func copyDualArch(ctx context.Context, opt CopyOptions, handler LineHandler) CopyResult {
	emit := func(format string, a ...any) {
		if handler != nil {
			handler(fmt.Sprintf(format, a...))
		}
	}
	fail := func(format string, a ...any) CopyResult {
		msg := fmt.Sprintf(format, a...)
		emit("%s", msg)
		return CopyResult{OK: false, StderrTail: msg}
	}

	// 1. 读源 manifest,看白名单平台命中几个。
	src, err := inspectSource(ctx, opt)
	if err != nil {
		return CopyResult{OK: false, StderrTail: err.Error()}
	}
	switch {
	case !src.isList:
		// 单平台镜像没有架构可挑,与「所有架构」等价:按原样复制。
		emit("源为单平台镜像,无需筛选架构,按原样复制")
		return copyArch(ctx, opt, ArchAll, handler)
	case len(src.matched) == 0:
		return fail("源镜像不包含 linux/amd64 与 linux/arm64(实际平台: %s),请把目标架构改为该镜像实际支持的架构", src.platforms())
	case len(src.matched) == 1:
		// 只命中一个平台:无需合并,目标得到该平台的单架构镜像。
		emit("源多架构镜像中仅命中 %s,按单架构复制", src.matched[0])
		return copyArch(ctx, opt, src.matched[0].Arch, handler)
	}

	// 2. 两个平台都在:合并前先校验工具与目标 tag,避免白复制一轮。
	if _, err := exec.LookPath(config.AppConfig.ManifestToolBin); err != nil {
		return fail("未找到 manifest-tool(%s),无法使用 AMD64+ARM64 模式;可用环境变量 MANIFEST_TOOL_BIN 指定路径", config.AppConfig.ManifestToolBin)
	}
	repo, tag, err := splitTagRef(opt.DstRef)
	if err != nil {
		return fail("%v", err)
	}

	// 3. 逐架构复制到临时 tag。
	var entries []manifestSpecEntry
	var pushed []string // 已推送的临时 tag(含失败的那一个,重试场景可顺带清掉陈旧 tag),失败时清理
	for _, p := range src.matched {
		tmp := repo + ":" + tag + "-" + p.Arch + "-tmp"
		emit("正在复制 %s → %s", p, tmp)
		pushed = append(pushed, tmp)
		tmpOpt := opt
		tmpOpt.DstRef = tmp
		res := copyArch(ctx, tmpOpt, p.Arch, handler)
		if !res.OK {
			msg := fmt.Sprintf("复制 %s 失败: %s", p, res.StderrTail)
			cleanupTempTags(ctx, opt, pushed, emit)
			return CopyResult{OK: false, StderrTail: msg}
		}
		entries = append(entries, manifestSpecEntry{Image: tmp, Platform: p})
	}

	// 4. 合并为 manifest list 并推到目标 tag。
	emit("正在合并 %d 个平台为 manifest list → %s", len(entries), opt.DstRef)
	if err := pushManifestList(ctx, opt, repo+":"+tag, entries, handler); err != nil {
		msg := "合并 manifest list 失败: " + err.Error()
		cleanupTempTags(ctx, opt, pushed, emit)
		return CopyResult{OK: false, StderrTail: msg}
	}

	// 5. 成功后【保留】临时 tag,不删除。很多仓库(如 registry:2)的「按 tag 删除」删的是 tag 指向的
	//    manifest 而不只是 tag 本身,删掉临时 tag 等于删掉 manifest list 的子镜像,目标镜像随即损坏
	//    (docker pull 报 manifest unknown)。子镜像正是靠这两个 tag 保持被引用;下次同步同一镜像时
	//    会被同名临时 tag 覆盖,不会无限累积。
	emit("已保留临时 tag %s(子镜像依赖它们被仓库引用,删除会损坏 manifest list;再次同步同一镜像时自动覆盖)", strings.Join(pushed, ", "))
	return CopyResult{OK: true}
}

// copyArch 以指定架构(amd64 / arm64 / all)对 opt.DstRef 执行一次 skopeo copy。
func copyArch(ctx context.Context, opt CopyOptions, arch string, handler LineHandler) CopyResult {
	opt.Arch = arch
	return Copy(ctx, opt, handler)
}

// sourceInfo 是源镜像 manifest 的概况。
type sourceInfo struct {
	isList   bool       // 是否为 manifest list
	matched  []platform // 白名单中命中的平台(按白名单顺序)
	allPlats []platform // list 里出现过的全部平台(去重),用于报错提示
}

func (s sourceInfo) platforms() string {
	if len(s.allPlats) == 0 {
		return "(无)"
	}
	parts := make([]string, 0, len(s.allPlats))
	for _, p := range s.allPlats {
		parts = append(parts, p.String())
	}
	return strings.Join(parts, ", ")
}

// inspectSource 用 skopeo inspect --raw 读源 manifest,统计白名单平台的命中情况。
func inspectSource(ctx context.Context, opt CopyOptions) (sourceInfo, error) {
	args := []string{"inspect", "--raw"}
	if opt.SrcInsecure {
		args = append(args, "--tls-verify=false")
	}
	if opt.SrcAuthFile != "" {
		args = append(args, "--authfile="+opt.SrcAuthFile)
	}
	args = append(args, "docker://"+opt.SrcRef)

	// 这一步的报错(源不可达、认证失败等)用户只能看到这一句,放宽 stderr 截断以免根因被切掉。
	raw, err := captureStdoutLimit(ctx, args, 2000)
	if err != nil {
		return sourceInfo{}, fmt.Errorf("读取源镜像 manifest 失败: %w", err)
	}
	return parseSourceManifest(raw)
}

// parseSourceManifest 解析 skopeo inspect --raw 的输出:带 manifests 字段的是 manifest list,
// 否则是单平台镜像的 manifest。没有 platform 的条目(非标准 list)忽略。
func parseSourceManifest(raw string) (sourceInfo, error) {
	var m struct {
		Manifests []struct {
			Platform *struct {
				OS           string `json:"os"`
				Architecture string `json:"architecture"`
			} `json:"platform"`
		} `json:"manifests"`
	}
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return sourceInfo{}, fmt.Errorf("解析源镜像 manifest 失败: %w", err)
	}
	info := sourceInfo{isList: len(m.Manifests) > 0}
	seen := map[platform]bool{}
	for _, e := range m.Manifests {
		if e.Platform == nil {
			continue
		}
		p := platform{e.Platform.OS, e.Platform.Architecture}
		if !seen[p] {
			seen[p] = true
			info.allPlats = append(info.allPlats, p)
		}
	}
	for _, want := range dualArchPlatforms {
		if seen[want] {
			info.matched = append(info.matched, want)
		}
	}
	return info, nil
}

// splitTagRef 把目标引用拆成 repo 与 tag。合并步骤要靠 tag 派生临时 tag,
// digest 引用(@sha256:...)或没有 tag 的目标无法使用本模式。
func splitTagRef(ref string) (repo, tag string, err error) {
	if i := strings.Index(ref, "@"); i >= 0 {
		return "", "", fmt.Errorf("目标 %q 是 digest 引用,AMD64+ARM64 模式要求目标镜像带 tag", ref)
	}
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		repo, tag = ref[:i], ref[i+1:]
	}
	if tag == "" {
		return "", "", fmt.Errorf("目标 %q 缺少 tag,AMD64+ARM64 模式要求目标镜像带 tag", ref)
	}
	if len(tag)+len("-amd64-tmp") > maxTagLen {
		return "", "", fmt.Errorf("目标 tag %q 过长,无法生成临时 tag", tag)
	}
	return repo, tag, nil
}

// manifestSpecEntry 是 manifest-tool push from-spec 里的一个平台条目。
type manifestSpecEntry struct {
	Image    string   `yaml:"image"`
	Platform platform `yaml:"platform"`
}

// manifestSpec 对应 manifest-tool push from-spec 的 YAML 输入:把 manifests 里的各平台镜像
// 合并成 manifest list,推到 image 指定的目标引用。
type manifestSpec struct {
	Image     string              `yaml:"image"`
	Manifests []manifestSpecEntry `yaml:"manifests"`
}

// pushManifestList 用 manifest-tool 把各平台的临时 tag 合并成 manifest list(默认 Docker
// manifest list 格式,兼容性最好)推到 target。凭证沿用目标的 skopeo auth.json。
func pushManifestList(ctx context.Context, opt CopyOptions, target string, entries []manifestSpecEntry, handler LineHandler) error {
	spec, err := yaml.Marshal(manifestSpec{Image: target, Manifests: entries})
	if err != nil {
		return fmt.Errorf("生成 manifest-tool spec 失败: %w", err)
	}
	specFile, err := os.CreateTemp("", "irs-manifest-spec-*.yaml")
	if err != nil {
		return fmt.Errorf("创建 manifest-tool spec 失败: %w", err)
	}
	specPath := specFile.Name()
	defer os.Remove(specPath) // spec 不含凭证,删除失败无碍
	if _, err := specFile.Write(spec); err != nil {
		_ = specFile.Close()
		return fmt.Errorf("写入 manifest-tool spec 失败: %w", err)
	}
	if err := specFile.Close(); err != nil {
		return fmt.Errorf("保存 manifest-tool spec 失败: %w", err)
	}

	args := []string{}
	if opt.DstAuthFile != "" {
		// manifest-tool 按裸主机名精确匹配凭证,skopeo auth.json 的键可能带 http(s):// 前缀,需派生一份。
		cfgPath, err := writeManifestToolConfig(opt.DstAuthFile, registryHostname(target))
		if err != nil {
			return fmt.Errorf("准备 manifest-tool 凭证失败: %w", err)
		}
		if cfgPath != "" {
			defer os.Remove(cfgPath)
			args = append(args, "--docker-cfg="+cfgPath)
		}
	}
	if opt.DstInsecure {
		args = append(args, "--insecure")
	}
	if opt.DstPlainHTTP {
		args = append(args, "--plain-http")
	}
	args = append(args, "push", "from-spec", specPath)

	tail := newRingBuffer(tailLines)
	if err := runBinWithStream(ctx, config.AppConfig.ManifestToolBin, args, func(line string) {
		tail.push(line)
		if handler != nil {
			handler(line)
		}
	}); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if t := tail.join("\n"); t != "" {
			return fmt.Errorf("%s", t)
		}
		return err
	}
	return nil
}

// registryHostname 返回引用的仓库主机名(不含 scheme,取第一个 '/' 之前,小写)。
func registryHostname(ref string) string {
	host, _, _ := strings.Cut(StripScheme(ref), "/")
	return strings.ToLower(host)
}

// writeManifestToolConfig 从 skopeo 的 auth.json 派生 manifest-tool(--docker-cfg)可用的 docker config:
// 只保留 hostname 对应的那一条凭证,并把键统一改写成裸主机名(manifest-tool 按仓库主机名精确匹配,
// 而 skopeo auth.json 的键可能带 http(s):// 前缀)。没有匹配项时返回空串(匿名访问,不传 --docker-cfg)。
// 返回的临时文件为 0600,调用方用完需删除。
func writeManifestToolConfig(authPath, hostname string) (string, error) {
	raw, err := os.ReadFile(authPath)
	if err != nil {
		return "", fmt.Errorf("读取凭证文件失败: %w", err)
	}
	var src authFile
	if err := json.Unmarshal(raw, &src); err != nil {
		return "", fmt.Errorf("解析凭证文件失败: %w", err)
	}
	dst := authFile{Auths: map[string]authEntry{}}
	for k, v := range src.Auths {
		if strings.EqualFold(StripScheme(k), hostname) {
			dst.Auths[hostname] = v
			break
		}
	}
	if len(dst.Auths) == 0 {
		return "", nil
	}
	data, err := json.Marshal(dst)
	if err != nil {
		return "", err
	}
	f, err := os.CreateTemp("", "irs-manifest-auth-*.json")
	if err != nil {
		return "", fmt.Errorf("创建凭证文件失败: %w", err)
	}
	path := f.Name()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", fmt.Errorf("写入凭证文件失败: %w", err)
	}
	_ = f.Close()
	// 0600,仅属主可读,避免凭证泄露。
	if err := os.Chmod(path, 0o600); err != nil {
		_ = os.Remove(path)
		return "", err
	}
	return path, nil
}

// cleanupTempTags 在同步失败时删除已推到目标仓库的临时 tag。尽力而为:任务已取消则跳过;
// 临时 tag 本就不存在(如本次复制在推送 tag 前就失败了)视为已清理;其余删除失败仅提示。
// 注意只在失败路径调用——成功后删除会损坏 manifest list,见 copyDualArch。
func cleanupTempTags(ctx context.Context, opt CopyOptions, refs []string, emit lineEmitter) {
	if len(refs) == 0 || ctx.Err() != nil {
		return
	}
	for _, ref := range refs {
		args := []string{"delete"}
		if opt.DstAuthFile != "" {
			args = append(args, "--authfile="+opt.DstAuthFile)
		}
		if opt.DstInsecure {
			args = append(args, "--tls-verify=false")
		}
		args = append(args, "docker://"+ref)
		tail := newRingBuffer(tailLines)
		if err := runWithStream(ctx, args, tail.push); err != nil && ctx.Err() == nil {
			if detail := tail.join("\n"); !isManifestNotFound(detail) {
				emit("警告: 删除临时 tag %s 失败,可手动清理: %v %s", ref, err, truncateForLog(detail))
			}
		}
	}
}

// isManifestNotFound 判断 skopeo 的输出是否表示 tag/manifest/仓库不存在
// (各仓库的报错措辞不一,同时匹配 OCI 错误码与常见英文描述)。
func isManifestNotFound(s string) bool {
	s = strings.ToLower(s)
	for _, kw := range []string{"manifest unknown", "manifest_unknown", "name_unknown", "not found", "404"} {
		if strings.Contains(s, kw) {
			return true
		}
	}
	return false
}

// ManifestToolVersion 返回 manifest-tool 的版本字符串,用于启动期自检;不可用时返回空串。
func ManifestToolVersion(ctx context.Context) string {
	var v string
	_ = runBinWithStream(ctx, config.AppConfig.ManifestToolBin, []string{"--version"}, func(line string) {
		if v == "" {
			v = line
		}
	})
	return v
}
