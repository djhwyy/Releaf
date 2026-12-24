package tool

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func newDummyTool(name string) Tool {
	return NewFuncTool(Spec{
		Name:        name,
		Description: "desc " + name,
		Parameters:  ObjectSchema(map[string]any{}),
	}, func(ctx context.Context, args json.RawMessage) (Result, error) {
		return TextResult("ok:" + name + ":" + string(args)), nil
	})
}

func TestRegistryDeferredTools(t *testing.T) {
	r := NewRegistry()
	if err := r.Register(newDummyTool("normal")); err != nil {
		t.Fatal(err)
	}
	if err := r.RegisterDeferred(newDummyTool("extra")); err != nil {
		t.Fatal(err)
	}
	if err := r.Register(newDummyTool("normal")); err == nil {
		t.Fatal("重复注册应报错")
	}

	// 初始只暴露 normal + 两个元工具
	specNames := make([]string, 0)
	for _, s := range r.Specs() {
		specNames = append(specNames, s.Name)
	}
	visible := map[string]bool{}
	for _, name := range specNames {
		visible[name] = true
	}
	if !visible["normal"] || visible["extra"] || !visible[MetaListExtraTools] || !visible[MetaLoadExtraTools] {
		t.Fatalf("unexpected specs: %v", specNames)
	}

	// 未加载的额外工具直接执行会得到错误提示
	res := r.Execute(context.Background(), "extra", json.RawMessage(`{}`))
	if !res.IsError || !strings.Contains(res.Content, "尚未加载") {
		t.Fatalf("unexpected result: %+v", res)
	}

	// list_extra_tools 应列出 extra
	res = r.Execute(context.Background(), MetaListExtraTools, nil)
	if res.IsError || !strings.Contains(res.Content, "extra") {
		t.Fatalf("list result: %+v", res)
	}

	// load_extra_tools 加载后，extra 出现在 specs 中且可执行
	res = r.Execute(context.Background(), MetaLoadExtraTools, json.RawMessage(`{"tools":["extra","not_exist"]}`))
	if !strings.Contains(res.Content, "已加载额外工具: extra") || !strings.Contains(res.Content, "not_exist") {
		t.Fatalf("load result: %+v", res)
	}
	found := false
	for _, s := range r.Specs() {
		if s.Name == "extra" {
			found = true
		}
	}
	if !found {
		t.Fatalf("extra 应在加载后出现: %+v", r.Specs())
	}
	res = r.Execute(context.Background(), "extra", json.RawMessage(`{"a":1}`))
	if res.IsError || !strings.Contains(res.Content, "ok:extra") {
		t.Fatalf("extra execute result: %+v", res)
	}
	if specs := r.DeferredSpecs(); len(specs) != 0 {
		t.Fatalf("加载后不应再有未加载的 deferred 工具: %+v", specs)
	}
}

func TestRegistryErrorsAndPanicRecovery(t *testing.T) {
	r := NewRegistry()
	if err := r.Register(newDummyTool("ok")); err != nil {
		t.Fatal(err)
	}
	panicTool := NewFuncTool(Spec{Name: "boom"}, func(ctx context.Context, args json.RawMessage) (Result, error) {
		panic("kaboom")
	})
	if err := r.Register(panicTool); err != nil {
		t.Fatal(err)
	}

	if res := r.Execute(context.Background(), "ok", json.RawMessage(`{bad json`)); !res.IsError || !strings.Contains(res.Content, "合法的 JSON") {
		t.Fatalf("invalid args result: %+v", res)
	}
	if res := r.Execute(context.Background(), "unknown", json.RawMessage(`{}`)); !res.IsError || !strings.Contains(res.Content, "未知工具") {
		t.Fatalf("unknown tool result: %+v", res)
	}
	if res := r.Execute(context.Background(), "boom", json.RawMessage(`{}`)); !res.IsError || !strings.Contains(res.Content, "panic") {
		t.Fatalf("panic result: %+v", res)
	}
	// 空参数应视为 {}
	res := r.Execute(context.Background(), "ok", nil)
	if res.IsError || res.Content != "ok:ok:{}" {
		t.Fatalf("empty args result: %+v", res)
	}
}

func TestRegistryReservedNames(t *testing.T) {
	r := NewRegistry()
	if err := r.Register(newDummyTool(MetaListExtraTools)); err == nil {
		t.Fatal("保留名应注册失败")
	}
	if err := r.Register(newDummyTool("")); err == nil {
		t.Fatal("空名应注册失败")
	}
}
