package api

// dual_arch_test 覆盖「AMD64+ARM64」架构取值(amd64arm64)在 API 层的接入:
// 创建任务可显式指定,也可作为系统默认架构;带 + 号的别名不被接受(规范值见 skopeo.ArchOptions)。

import (
	"net/http"
	"strings"
	"testing"

	"images-repo-sync/internal/model"
	"images-repo-sync/internal/skopeo"
	"images-repo-sync/internal/testutil"
)

func TestTaskCreateDualArch(t *testing.T) {
	testutil.UseFakeSkopeo(t)
	r, db, token := newAuthed(t)
	dst := createRegistryViaAPI(t, r, token, "dst", "dst.example.com", "generic")

	// 显式指定:任务落库与返回视图都是 amd64arm64。
	var vo struct {
		ID   uint   `json:"id"`
		Arch string `json:"arch"`
	}
	w := do(r, token, http.MethodPost, "/api/tasks", map[string]any{
		"target_registry_ids": []uint{dst}, "mode": "flat", "target_project": "p",
		"arch": skopeo.ArchAMD64ARM64, "refs": []string{"nginx"},
	})
	if w.Code != http.StatusOK {
		t.Fatalf("创建失败: %d %s", w.Code, w.Body.String())
	}
	decode(t, w, &vo)
	if vo.Arch != skopeo.ArchAMD64ARM64 {
		t.Errorf("返回的 arch = %q, want %q", vo.Arch, skopeo.ArchAMD64ARM64)
	}
	var task model.SyncTask
	if err := db.First(&task, vo.ID).Error; err != nil {
		t.Fatalf("加载任务失败: %v", err)
	}
	if task.Arch != skopeo.ArchAMD64ARM64 {
		t.Errorf("落库的 arch = %q, want %q", task.Arch, skopeo.ArchAMD64ARM64)
	}

	// 带 + 号的别名不是规范值:400,且报错文案列出全部可选值。
	w = do(r, token, http.MethodPost, "/api/tasks", map[string]any{
		"target_registry_ids": []uint{dst}, "mode": "flat", "target_project": "p",
		"arch": "amd64+arm64", "refs": []string{"nginx"},
	})
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "架构参数无效") ||
		!strings.Contains(w.Body.String(), skopeo.ArchAMD64ARM64) {
		t.Errorf("别名应 400 并提示规范值: %d %s", w.Code, w.Body.String())
	}

	// 设为系统默认架构后,新建任务不带 arch 即取默认值。
	if w := do(r, token, http.MethodPut, "/api/settings", map[string]any{"default_arch": skopeo.ArchAMD64ARM64}); w.Code != http.StatusOK {
		t.Fatalf("默认架构设为 %s 失败: %d %s", skopeo.ArchAMD64ARM64, w.Code, w.Body.String())
	}
	vo.ID, vo.Arch = 0, ""
	w = do(r, token, http.MethodPost, "/api/tasks", map[string]any{
		"target_registry_ids": []uint{dst}, "mode": "flat", "target_project": "p", "refs": []string{"redis"},
	})
	if w.Code != http.StatusOK {
		t.Fatalf("未带 arch 创建失败: %d %s", w.Code, w.Body.String())
	}
	decode(t, w, &vo)
	if vo.Arch != skopeo.ArchAMD64ARM64 {
		t.Errorf("未指定 arch 时应取默认架构 %q,实际 %q", skopeo.ArchAMD64ARM64, vo.Arch)
	}
	// 还原默认值,避免影响同进程内依赖默认 amd64 的其他用例。
	do(r, token, http.MethodPut, "/api/settings", map[string]any{"default_arch": skopeo.ArchAMD64})
}
