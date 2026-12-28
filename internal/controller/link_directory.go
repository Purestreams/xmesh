package controller

import "net/url"

// LinkDirectory is admin-only. Keep subscription tokens out of dashboard JSON.
func (p panelData) LinkDirectory() []directoryLink {
	var rows []directoryLink
	for _, u := range p.UserList {
		status := p.SubscriptionCounts[u.ID]
		if u.Archived {
			status = "已归档"
		} else if !u.Enabled {
			status = "停用"
		}
		rows = append(rows, directoryLink{"subscription", "用户订阅", u.Name, status, p.PublicURL + "/subscription/" + u.SubscriptionToken})
	}
	for _, g := range p.GrantList {
		if !grantHY2Available(p.State, g, p.Now) {
			continue
		}
		route := p.Attachments[g.AttachmentID]
		gw := p.Gateways[route.GatewayID]
		status := p.NodeStatus[gw.ID]
		user := p.Users[g.UserID]
		name := user.Name + " · " + routeDisplayName(p.State, route)
		address := p.PublicURL + "/subscription/" + user.SubscriptionToken + "?format=hysteria2&grant=" + url.QueryEscape(g.ID)
		rows = append(rows, directoryLink{"hy2", "HY2", name, "默认入口", address})
		if gw.IPv6IngressHost() != "" && status.IPv6IngressReady && gatewayIPv6Supported(status.BinaryVersion) {
			rows = append(rows, directoryLink{"hy2", "HY2", name, "IPv6", address + "&family=6"})
		}
	}
	return rows
}

type directoryLink struct{ Kind, Label, Name, Status, URL string }

const directoryTemplate = `{{define "directory-rows"}}<div id="directory-rows">
{{range .LinkDirectory}}<div class="directory-row" data-kind="{{.Kind}}">
<div><small data-i18n>{{.Label}}</small><strong>{{.Name}}</strong><span class="muted" data-i18n>{{.Status}}</span></div>
<input readonly aria-label="{{.Name}} URL" value="{{.URL}}"><button type="button" class="secondary" data-copy="{{.URL}}" data-i18n>复制链接</button>
</div>{{end}}</div>{{end}}`
