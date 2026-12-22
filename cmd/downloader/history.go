package main

import (
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/backtraxe/downloader-go/internal/history"
)

const historyUsage = `用法：
  dl-go history list [--limit N]       列出作品下载记录
  dl-go history show <work-key>        查看一部作品的完整记录
  dl-go history forget <work-key>      删除一部作品记录
  dl-go history forget-author <site> <author-id>
                                      删除用户主页续传游标`

func runHistoryCommand(args []string, dataDir string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, historyUsage)
		return 2
	}
	store := history.Open(dataDir)
	switch args[0] {
	case "list":
		limit := 20
		if len(args) == 3 && (args[1] == "--limit" || args[1] == "-n") {
			value, err := strconv.Atoi(args[2])
			if err != nil || value <= 0 {
				fmt.Fprintf(stderr, "非法 limit %q\n", args[2])
				return 2
			}
			limit = value
		} else if len(args) != 1 {
			fmt.Fprintln(stderr, historyUsage)
			return 2
		}
		records, err := store.ListWorks(limit)
		if err != nil {
			fmt.Fprintf(stderr, "读取历史失败：%v\n", err)
			return 1
		}
		for _, rec := range records {
			title := strings.NewReplacer("\t", " ", "\r", " ", "\n", " ").Replace(rec.Author + "/" + rec.Title)
			fmt.Fprintf(stdout, "%s\t%s\t%d\t%s\n", rec.Key, rec.LastStatus, len(rec.Files), title)
		}
		return 0
	case "show":
		if len(args) != 2 {
			fmt.Fprintln(stderr, historyUsage)
			return 2
		}
		rec, found, err := store.Get(args[1])
		if err != nil {
			fmt.Fprintf(stderr, "读取历史失败：%v\n", err)
			return 1
		}
		if !found {
			fmt.Fprintf(stderr, "未找到记录：%s\n", args[1])
			return 1
		}
		data, err := json.MarshalIndent(rec, "", "  ")
		if err != nil {
			fmt.Fprintf(stderr, "编码历史失败：%v\n", err)
			return 1
		}
		fmt.Fprintln(stdout, string(data))
		return 0
	case "forget":
		if len(args) != 2 {
			fmt.Fprintln(stderr, historyUsage)
			return 2
		}
		found, err := store.DeleteWorkFound(args[1])
		if err != nil {
			fmt.Fprintf(stderr, "删除历史失败：%v\n", err)
			return 1
		}
		if !found {
			fmt.Fprintf(stderr, "未找到作品记录：%s\n", args[1])
			return 1
		}
		fmt.Fprintf(stdout, "已删除作品记录：%s\n", args[1])
		return 0
	case "forget-author":
		if len(args) != 3 {
			fmt.Fprintln(stderr, historyUsage)
			return 2
		}
		site := normalizeHistorySite(args[1])
		if site == "" {
			fmt.Fprintln(stderr, "site 仅支持 douyin / xiaohongshu（xhs）/ bilibili")
			return 2
		}
		key := history.AuthorKey(site, args[2])
		if key == "" {
			fmt.Fprintln(stderr, "author-id 不能为空")
			return 2
		}
		found, err := store.DeleteAuthorFound(key)
		if err != nil {
			fmt.Fprintf(stderr, "删除游标失败：%v\n", err)
			return 1
		}
		if !found {
			fmt.Fprintf(stderr, "未找到用户游标：%s\n", key)
			return 1
		}
		fmt.Fprintf(stdout, "已删除用户游标：%s\n", key)
		return 0
	default:
		fmt.Fprintf(stderr, "未知 history 子命令 %q\n%s\n", args[0], historyUsage)
		return 2
	}
}

func normalizeHistorySite(site string) string {
	switch strings.ToLower(strings.TrimSpace(site)) {
	case "douyin":
		return "douyin"
	case "xhs", "rednote", "xiaohongshu":
		return "xiaohongshu"
	case "bilibili":
		return "bilibili"
	default:
		return ""
	}
}
