// Command revalidate prints an offline catalog review. It never contacts providers.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"time"

	"para/internal/catalog"
)

func main() {
	path := flag.String("config", "config.yaml", "검토할 카탈로그 YAML 경로")
	flag.Parse()
	report, err := catalog.Inspect(*path, time.Now())
	if err == nil {
		encoder := json.NewEncoder(os.Stdout)
		encoder.SetIndent("", "  ")
		err = encoder.Encode(report)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "카탈로그 검토 실패:", err)
		os.Exit(1)
	}
}
