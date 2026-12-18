// Command migrate upgrades an existing PARA quota database offline.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"

	"para/internal/quota"
)

func main() {
	path := flag.String("db", "", "기존 quota SQLite 파일 경로")
	flag.Parse()
	if *path == "" || flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}
	if err := quota.Migrate(context.Background(), *path); err != nil {
		fmt.Fprintln(os.Stderr, "quota DB 마이그레이션 실패:", err)
		os.Exit(1)
	}
	fmt.Printf("quota DB 스키마 버전: %d\n", quota.SchemaVersion)
}
