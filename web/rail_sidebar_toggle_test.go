package web

import (
	"os"
	"strings"
	"testing"
)

func TestIconRailHasNoExpandToggle(t *testing.T) {
	htmlRaw, err := os.ReadFile("index.html")
	if err != nil {
		t.Fatal(err)
	}
	html := string(htmlRaw)
	if strings.Contains(html, `id="railSidebarToggle"`) || strings.Contains(html, `data-tooltip="展开导航"`) || strings.Contains(html, `aria-label="展开导航"`) {
		t.Fatal("icon rail must not offer an expand control")
	}
	bottom := strings.Index(html, `class="rail-bottom"`)
	settings := strings.Index(html, `id="railSettingsEntry"`)
	if bottom < 0 || settings < bottom {
		t.Fatal("settings entry must stay in the icon rail")
	}
	railIdx := strings.Index(html, `id="platformRail"`)
	sidebarIdx := strings.Index(html, `class="platform-sidebar"`)
	if railIdx < 0 || sidebarIdx < 0 || railIdx > sidebarIdx {
		t.Fatal("index.html must place #platformRail before .platform-sidebar")
	}
	railHTML := html[railIdx:sidebarIdx]
	sidebarHTML := html[sidebarIdx:]
	for _, view := range []string{"runs", "aiSchedules", "sops"} {
		needle := `data-view="` + view + `"`
		if !strings.Contains(railHTML, needle) || strings.Contains(sidebarHTML, needle) {
			t.Fatalf("%s must live on the primary left rail and not be duplicated in the settings sidebar", view)
		}
	}

	for _, want := range []string{`class="rail-group-divider"`, `class="rail-indicator"`, `id="runsNavBadge"`, `id="schedulesNavBadge"`, `id="railCommandTrigger"`, `data-shortcut="G R"`} {
		if !strings.Contains(railHTML, want) {
			t.Fatalf("#platformRail must contain %s", want)
		}
	}
	if !strings.Contains(sidebarHTML, `<p>个人</p>`) {
		t.Fatal("settings sidebar must group 个人配置 and AI 助手 under <p>个人</p>")
	}

	if !strings.Contains(html, `id="flowBackBtn"`) {
		t.Fatal("flow designer must contain a back button")
	}
	if !strings.Contains(html, `data-ai-schedule-tab="executions">调度记录`) {
		t.Fatal("scheduled job history tab must be named 调度记录")
	}

	app, err := os.ReadFile("app.js")
	if err != nil {
		t.Fatal(err)
	}
	src := string(app)
	if strings.Contains(src, "railSidebarToggle") || strings.Contains(src, "setPlatformRailExpanded(") || strings.Contains(src, "platform-rail-expanded") || strings.Contains(src, "只显示图标") {
		t.Fatal("icon rail expand toggle must be removed")
	}

	css, err := os.ReadFile("product-v4.css")
	if err != nil {
		t.Fatal(err)
	}
	sheet := string(css)
	if strings.Contains(sheet, "platform-rail-expanded") || strings.Contains(sheet, "--rail-w: 240px") {
		t.Fatal("icon rail must stay at the icon width")
	}
	if !strings.Contains(sheet, "--rail-w: 68px") || !strings.Contains(sheet, ".platform-rail .rail-btn .rail-label") || !strings.Contains(sheet, ".platform-rail .rail-user .rail-label") {
		t.Fatal("icon rail must stay at its compact width with short button labels and hidden avatar text")
	}
}
