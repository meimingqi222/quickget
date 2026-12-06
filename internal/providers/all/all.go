// Package all 汇总注册全部内置网盘插件。
// 新增内置网盘时，只需在此增加一行 blank import 即可同时在桌面端与 quickgetd 生效。
package all

import (
	_ "github.com/meimingqi222/quickget/internal/providers/baidu"
	_ "github.com/meimingqi222/quickget/internal/providers/pan115"
	_ "github.com/meimingqi222/quickget/internal/providers/quark"
)
