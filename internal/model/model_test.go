package model

import "testing"

// 汇总时刻来自设置页和数据库，两种来源都可能给出不规范的值。
// 归一化必须收敛到能比较的 HH:MM，否则调度器会永远等不到那个时刻。
func TestNormalizeAutoNotifyTime(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", AutoNotifyTimeDefault}, // 老库没有这个字段
		{"09:00", "09:00"},
		{"00:00", "00:00"},
		{"21:30", "21:30"},
		{"23:59", "23:59"},
		{"9:30", AutoNotifyTimeDefault},   // 少一位
		{"09:0", AutoNotifyTimeDefault},   // 少一位
		{"24:00", AutoNotifyTimeDefault},  // 小时越界
		{"12:60", AutoNotifyTimeDefault},  // 分钟越界
		{"ab:cd", AutoNotifyTimeDefault},  // 非数字
		{"12-30", AutoNotifyTimeDefault},  // 分隔符不对
		{"21:30 ", AutoNotifyTimeDefault}, // 带空格
	}
	for _, c := range cases {
		if got := NormalizeAutoNotifyTime(c.in); got != c.want {
			t.Errorf("NormalizeAutoNotifyTime(%q) = %q，期望 %q", c.in, got, c.want)
		}
	}
}

func TestAutoNotifyMinutes(t *testing.T) {
	cases := []struct {
		in   string
		want int
	}{
		{"", 9 * 60}, // 老库默认 9 点
		{"00:00", 0},
		{"09:00", 540},
		{"21:30", 1290},
		{"23:59", 1439},
		{"99:99", 540}, // 非法回落到默认
	}
	for _, c := range cases {
		if got := AutoNotifyMinutes(c.in); got != c.want {
			t.Errorf("AutoNotifyMinutes(%q) = %d，期望 %d", c.in, got, c.want)
		}
	}
}
