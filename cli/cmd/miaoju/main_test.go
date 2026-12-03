package main

import "testing"

func TestEndpointDirRequired(t *testing.T) {
	env := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}
	if endpointDirRequired(env(nil)) {
		t.Fatal("开发者本人的终端不该被要求显式指定地址文件目录")
	}
	if endpointDirRequired(env(map[string]string{workerRoleEnv: ""})) {
		t.Fatal("空值不算 worker")
	}
	if !endpointDirRequired(env(map[string]string{workerRoleEnv: "worker"})) {
		t.Fatalf("%s 非空就是开发 worker", workerRoleEnv)
	}
}
