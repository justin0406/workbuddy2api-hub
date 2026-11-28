package main

// panelcmd.go —— `-set-panel-password` 子流程：交互式设置面板口令。
//
// 为什么做成独立文件：main.go 已有 800+ 行，这里自成一条命令路径，不掺启动逻辑。
//
// 安全取舍：
//   - 口令从 stdin 读入，不走命令行参数（参数会进 shell history 与进程列表）；
//   - 终端回显**不屏蔽**——屏蔽需要 x/term 依赖且在 Windows/路由器串口上行为不一，
//     本仓的取舍是提示用户在私密终端操作；
//   - config.json 只落 PBKDF2 信封，明文只存在于输入瞬间。

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"

	"github.com/justin0406/workbuddy2api-hub/internal/auth"
)

func runSetPanelPassword(cfgPath string) error {
	cfg, err := Load(cfgPath)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		// 首次运行（还没生成 config.json）：先落推荐配置再设口令，与正常启动同路径。
		if _, werr := WriteDefault(cfgPath); werr != nil {
			return werr
		}
		if cfg, err = Load(cfgPath); err != nil {
			return err
		}
	}

	pw, err := readTwice(os.Stdin)
	if err != nil {
		return err
	}
	enc, err := auth.HashPanelPassword(pw, 0)
	if err != nil {
		return err
	}
	cfg.Panel.PasswordHash = enc

	out, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	if err := os.WriteFile(cfgPath, out, 0o600); err != nil {
		return fmt.Errorf("write config: %w", err)
	}
	fmt.Printf("面板口令已更新（PBKDF2 信封写入 %s）。\n"+
		"重启服务后生效；之后面板用口令登录，api_key 不再能打开面板。\n"+
		"如需改回共用 api_key：删掉 config.json 里 panel.password_hash 字段并重启。\n", cfgPath)
	return nil
}

// readTwice 读两次口令并要求一致；返回首个输入。
func readTwice(r io.Reader) (string, error) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 256), 256)
	for {
		fmt.Print("设置面板口令（至少 8 位，终端会回显，请在私密环境操作）: ")
		if !sc.Scan() {
			return "", fmt.Errorf("read password: %w", sc.Err())
		}
		first := sc.Text()
		if err := validatePw(first); err != nil {
			fmt.Println(err)
			continue
		}
		fmt.Print("再输一遍确认: ")
		if !sc.Scan() {
			return "", fmt.Errorf("read confirm: %w", sc.Err())
		}
		if sc.Text() != first {
			fmt.Println("两次输入不一致，请重来。")
			continue
		}
		return first, nil
	}
}

func validatePw(pw string) error {
	if len(pw) < auth.PanelPasswordMinLen {
		return fmt.Errorf("口令太短：至少 %d 位", auth.PanelPasswordMinLen)
	}
	return nil
}
