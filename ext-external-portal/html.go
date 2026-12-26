package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html/template"
	"sort"
	"strings"
)

type htmlDocField struct {
	Key   string
	Value string
}

type htmlLineRow struct {
	LineID string
	Cells  []string
}

type portalPageData struct {
	View         ExternalPortalView
	DocTypeLabel string
	RoleLabel    string
	StatusLabel  string
	StatusClass  string
	ShortHash    string
	DocFields    []htmlDocField
	Columns      []string
	Rows         []htmlLineRow
}

type portalErrorData struct {
	Code    int
	Title   string
	Message string
}

var (
	portalPageTmpl  = template.Must(template.New("portal").Parse(portalPageTemplateHTML))
	portalErrorTmpl = template.Must(template.New("portal_error").Parse(portalErrorTemplateHTML))
)

// RenderPortalHTML renders a self-contained, zero-external-link, XSS-escaped HTML5 reconciliation page.
// Only ExternalPortalView is accepted — internal whispers can never enter this template.
func RenderPortalHTML(view ExternalPortalView) (string, error) {
	cols := collectLineColumns(view.LineItems)
	rows := make([]htmlLineRow, 0, len(view.LineItems))
	for _, item := range view.LineItems {
		cells := make([]string, len(cols))
		for i, col := range cols {
			cells[i] = formatDisplayValue(item[col])
		}
		rows = append(rows, htmlLineRow{
			LineID: anyToString(item["line_id"]),
			Cells:  cells,
		})
	}

	docFields := make([]htmlDocField, 0, len(view.Document))
	docKeys := make([]string, 0, len(view.Document))
	for k := range view.Document {
		docKeys = append(docKeys, k)
	}
	sort.Strings(docKeys)
	for _, k := range docKeys {
		docFields = append(docFields, htmlDocField{
			Key:   k,
			Value: formatDisplayValue(view.Document[k]),
		})
	}

	shortHash := view.ContentHash
	if len(shortHash) > 16 {
		shortHash = shortHash[:16]
	}

	data := portalPageData{
		View:         view,
		DocTypeLabel: docTypeDisplayLabel(view.DocType),
		RoleLabel:    partnerRoleDisplayLabel(view.PartnerRole),
		StatusLabel:  statusDisplayLabel(view.Status),
		StatusClass:  statusBadgeClass(view.Status),
		ShortHash:    shortHash,
		DocFields:    docFields,
		Columns:      cols,
		Rows:         rows,
	}

	var buf bytes.Buffer
	if err := portalPageTmpl.Execute(&buf, data); err != nil {
		return "", fmt.Errorf("render portal html: %w", err)
	}
	return buf.String(), nil
}

// RenderPortalErrorHTML renders a safe, self-contained HTML error page for invalid/expired/revoked links.
func RenderPortalErrorHTML(code int, title, message string) string {
	var buf bytes.Buffer
	_ = portalErrorTmpl.Execute(&buf, portalErrorData{
		Code:    code,
		Title:   title,
		Message: message,
	})
	return buf.String()
}

func collectLineColumns(lines []map[string]any) []string {
	preferred := []string{"line_id", "sku", "name", "description", "spec", "qty", "quantity", "unit", "unit_price", "amount", "remark"}
	present := make(map[string]struct{})
	for _, line := range lines {
		for k := range line {
			present[k] = struct{}{}
		}
	}
	cols := make([]string, 0, len(present))
	seen := make(map[string]struct{}, len(present))
	for _, k := range preferred {
		if _, ok := present[k]; ok {
			cols = append(cols, k)
			seen[k] = struct{}{}
		}
	}
	var extras []string
	for k := range present {
		if _, ok := seen[k]; !ok {
			extras = append(extras, k)
		}
	}
	sort.Strings(extras)
	return append(cols, extras...)
}

func formatDisplayValue(v any) string {
	if v == nil {
		return ""
	}
	switch x := v.(type) {
	case string:
		return x
	case json.Number:
		return x.String()
	case map[string]any, []any:
		b, err := json.Marshal(x)
		if err != nil {
			return fmt.Sprint(x)
		}
		return string(b)
	default:
		return fmt.Sprint(x)
	}
}

func docTypeDisplayLabel(docType string) string {
	switch docType {
	case DocTypeQuotation:
		return "报价单 / Quotation"
	case DocTypePurchaseOrder:
		return "采购单 / Purchase Order"
	case DocTypeDeliveryNote:
		return "发货单 / Delivery Note"
	case DocTypeMonthlyStatement:
		return "月结对账单 / Monthly Statement"
	default:
		return docType
	}
}

func partnerRoleDisplayLabel(role string) string {
	if role == PartnerRoleSupplier {
		return "供应商 / Supplier"
	}
	return "客户 / Customer"
}

func statusDisplayLabel(status string) string {
	switch status {
	case StatusSigned:
		return "已电子签认锁定 / Signed & Locked"
	case StatusDisputed:
		return "存在争议待处理 / Disputed"
	case StatusRevoked:
		return "已撤销 / Revoked"
	case StatusExpired:
		return "已过期 / Expired"
	default:
		return "待核对签认 / Pending Confirmation"
	}
}

func statusBadgeClass(status string) string {
	switch status {
	case StatusSigned:
		return "badge-signed"
	case StatusDisputed:
		return "badge-disputed"
	case StatusRevoked, StatusExpired:
		return "badge-revoked"
	default:
		return "badge-active"
	}
}

const portalPageTemplateHTML = `<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{.View.Title}} · 外部安全对账页</title>
<style>
  :root { color-scheme: light; --bg: #f6f8fb; --card: #ffffff; --border: #e2e8f0; --text: #0f172a; --muted: #475569; --primary: #1d4ed8; --success: #047857; --warn: #b45309; --danger: #b91c1c; }
  * { box-sizing: border-box; }
  body { margin: 0; font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", "PingFang SC", "Hiragino Sans GB", "Microsoft YaHei", sans-serif; background: var(--bg); color: var(--text); line-height: 1.55; }
  .wrap { max-width: 980px; margin: 28px auto; padding: 0 16px 48px; }
  .card { background: var(--card); border: 1px solid var(--border); border-radius: 12px; padding: 20px 24px; margin-bottom: 18px; box-shadow: 0 1px 2px rgba(15,23,42,.04); }
  .header { display: flex; flex-wrap: wrap; justify-content: space-between; align-items: flex-start; gap: 12px; border-bottom: 1px solid var(--border); padding-bottom: 16px; margin-bottom: 16px; }
  h1 { margin: 0 0 6px; font-size: 22px; font-weight: 700; }
  h2 { margin: 0 0 12px; font-size: 16px; font-weight: 600; }
  .sub { color: var(--muted); font-size: 13px; }
  .badge { display: inline-block; padding: 4px 10px; border-radius: 999px; font-size: 12px; font-weight: 600; }
  .badge-active { background: #dbeafe; color: #1e40af; }
  .badge-disputed { background: #fef3c7; color: #92400e; }
  .badge-signed { background: #d1fae5; color: #065f46; }
  .badge-revoked { background: #fee2e2; color: #991b1b; }
  .grid { display: grid; grid-template-columns: repeat(auto-fit, minmax(200px, 1fr)); gap: 12px; }
  .kv { background: #f8fafc; border: 1px solid var(--border); border-radius: 8px; padding: 10px 12px; }
  .kv .k { font-size: 12px; color: var(--muted); }
  .kv .v { font-size: 14px; font-weight: 600; word-break: break-word; }
  .table-wrap { overflow-x: auto; }
  table { width: 100%; border-collapse: collapse; font-size: 13px; }
  th, td { padding: 10px 12px; border-bottom: 1px solid var(--border); text-align: left; }
  th { background: #f8fafc; font-weight: 600; color: #334155; white-space: nowrap; }
  .item-box { border: 1px solid var(--border); border-radius: 8px; padding: 12px; margin-bottom: 10px; background: #fcfdff; }
  .item-meta { font-size: 12px; color: var(--muted); margin-bottom: 4px; }
  .proof-box { background: #ecfdf5; border: 1px solid #a7f3d0; border-radius: 10px; padding: 16px; }
  .mono { font-family: ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace; font-size: 12px; word-break: break-all; }
  form.action-form { display: grid; gap: 10px; margin-top: 12px; }
  .row-2 { display: grid; grid-template-columns: repeat(auto-fit, minmax(200px, 1fr)); gap: 10px; }
  label { display: block; font-size: 12px; font-weight: 600; color: var(--muted); margin-bottom: 4px; }
  input, select, textarea { width: 100%; padding: 8px 10px; border: 1px solid #cbd5e1; border-radius: 8px; font: inherit; font-size: 13px; background: #fff; }
  textarea { min-height: 70px; resize: vertical; }
  button { cursor: pointer; border: 0; border-radius: 8px; padding: 9px 16px; font-size: 13px; font-weight: 600; color: #fff; background: var(--primary); }
  button.btn-success { background: var(--success); }
  button.btn-warn { background: var(--warn); }
  .msg { font-size: 13px; margin-top: 8px; }
  .footer { text-align: center; color: var(--muted); font-size: 12px; margin-top: 16px; }
  .mt-14 { margin-top: 14px; }
  .mt-8 { margin-top: 8px; }
  .proof-title { font-weight: 700; color: #065f46; margin-bottom: 8px; }
</style>
</head>
<body>
<div class="wrap">
  <div class="card">
    <div class="header">
      <div>
        <h1>{{.View.Title}}</h1>
        <div class="sub">{{.DocTypeLabel}} · 单号 {{.View.DocNo}}{{if .View.IssuerName}} · 发起方：{{.View.IssuerName}}{{end}}</div>
      </div>
      <span class="badge {{.StatusClass}}">{{.StatusLabel}}</span>
    </div>
    <div class="grid">
      <div class="kv"><div class="k">对账对象 ({{.RoleLabel}})</div><div class="v">{{.View.PartnerName}}</div></div>
      {{if .View.TotalAmount}}<div class="kv"><div class="k">单据总金额</div><div class="v">{{if .View.Currency}}{{.View.Currency}} {{end}}{{.View.TotalAmount}}</div></div>{{end}}
      <div class="kv"><div class="k">链接有效期 (UTC)</div><div class="v">{{.View.ExpiresAt.Format "2006-01-02 15:04:05"}}</div></div>
      <div class="kv"><div class="k">防篡改哈希指纹 (SHA-256)</div><div class="v mono">{{.ShortHash}}...</div></div>
    </div>
    {{if .DocFields}}
    <div class="grid mt-14">
      {{range .DocFields}}
      <div class="kv"><div class="k">{{.Key}}</div><div class="v">{{.Value}}</div></div>
      {{end}}
    </div>
    {{end}}
  </div>

  <div class="card">
    <h2>单据明细清单</h2>
    {{if .Rows}}
    <div class="table-wrap">
      <table>
        <thead>
          <tr>{{range .Columns}}<th>{{.}}</th>{{end}}</tr>
        </thead>
        <tbody>
          {{range .Rows}}
          <tr>{{range .Cells}}<td>{{.}}</td>{{end}}</tr>
          {{end}}
        </tbody>
      </table>
    </div>
    {{else}}
    <div class="sub">暂无明细行记录。</div>
    {{end}}
  </div>

  <div class="card">
    <h2>逐行争议记录 ({{len .View.Disputes}})</h2>
    {{if .View.Disputes}}
      {{range .View.Disputes}}
      <div class="item-box">
        <div class="item-meta">行号: <strong>{{.LineID}}</strong> · 提交人: {{.Author}} · 状态: {{.Status}} · {{.CreatedAt.Format "2006-01-02 15:04:05"}} UTC</div>
        <div>{{.Reason}}</div>
        {{if .ExpectedValue}}<div class="sub">期望核对值：{{.ExpectedValue}}</div>{{end}}
      </div>
      {{end}}
    {{else}}
      <div class="sub">当前无争议记录。如发现数量、单价或金额不符，可在下方按行号提交争议。</div>
    {{end}}

    {{if not .View.Locked}}
    <form class="action-form" id="dispute-form">
      <div class="row-2">
        <div>
          <label for="dispute-line">明细行号</label>
          <select id="dispute-line" name="line_id">
            <option value="header">整单 / 表头 (header)</option>
            {{range .Rows}}<option value="{{.LineID}}">{{.LineID}}</option>{{end}}
          </select>
        </div>
        <div>
          <label for="dispute-author">提交人姓名</label>
          <input id="dispute-author" name="author" required placeholder="例如：张经理">
        </div>
      </div>
      <div>
        <label for="dispute-expected">期望核对值（可选）</label>
        <input id="dispute-expected" name="expected_value" placeholder="例如：实收数量 480 件">
      </div>
      <div>
        <label for="dispute-reason">争议说明</label>
        <textarea id="dispute-reason" name="reason" required placeholder="请填写具体的数量、单价或金额差异说明"></textarea>
      </div>
      <div><button type="submit" class="btn-warn">提交明细争议</button></div>
      <div id="dispute-msg" class="msg"></div>
    </form>
    {{end}}
  </div>

  <div class="card">
    <h2>外部留言与回执说明 ({{len .View.ExternalComments}})</h2>
    {{if .View.ExternalComments}}
      {{range .View.ExternalComments}}
      <div class="item-box">
        <div class="item-meta">{{.Author}} ({{.Kind}}) · {{.CreatedAt.Format "2006-01-02 15:04:05"}} UTC{{if .ReceiptRef}} · 回执号：{{.ReceiptRef}}{{end}}</div>
        <div>{{.Message}}</div>
      </div>
      {{end}}
    {{else}}
      <div class="sub">暂无外部沟通记录或付款/签收回执。</div>
    {{end}}

    {{if not .View.Locked}}
    <form class="action-form" id="comment-form">
      <div class="row-2">
        <div>
          <label for="comment-author">姓名</label>
          <input id="comment-author" name="author" required placeholder="例如：财务李女士">
        </div>
        <div>
          <label for="comment-kind">类型</label>
          <select id="comment-kind" name="kind">
            <option value="comment">沟通留言</option>
            <option value="receipt">付款/签收回执</option>
          </select>
        </div>
      </div>
      <div>
        <label for="comment-receipt">回执单号 / 流水号（可选）</label>
        <input id="comment-receipt" name="receipt_ref" placeholder="例如：BANK-20261225-0088">
      </div>
      <div>
        <label for="comment-message">说明内容</label>
        <textarea id="comment-message" name="message" required placeholder="填写沟通备注或回执核对说明"></textarea>
      </div>
      <div><button type="submit">提交外部留言 / 回执</button></div>
      <div id="comment-msg" class="msg"></div>
    </form>
    {{end}}
  </div>

  <div class="card">
    <h2>电子签认与防篡改存证</h2>
    {{if .View.Signoff}}
    <div class="proof-box">
      <div class="proof-title">该单据已完成电子签认并锁定，内容不可篡改</div>
      <div class="sub">签认人：<strong>{{.View.Signoff.SignerName}}</strong>{{if .View.Signoff.SignerTitle}} ({{.View.Signoff.SignerTitle}}){{end}}</div>
      <div class="sub">签认时间 (UTC)：{{.View.Signoff.SignedAt.Format "2006-01-02 15:04:05"}} · 来源 IP：{{.View.Signoff.SourceIP}}</div>
      <div class="sub">签认声明：{{.View.Signoff.Statement}}</div>
      <div class="mono mt-8">单据快照 SHA-256：{{.View.Signoff.DocumentSHA256}}</div>
      <div class="mono">存证摘要 SHA-256：{{.View.Signoff.ProofSHA256}}</div>
    </div>
    {{else}}
    <div class="sub">核对上述单据明细无误后，填写签认人信息并点击下方按钮完成电子签认。签认后系统将自动固化时间、来源 IP 与单据不可变 SHA-256 快照并锁定。</div>
    <form class="action-form" id="signoff-form">
      <div class="row-2">
        <div>
          <label for="signer-name">签认人姓名</label>
          <input id="signer-name" name="signer_name" required placeholder="请填写您的真实姓名">
        </div>
        <div>
          <label for="signer-title">职务 / 部门（可选）</label>
          <input id="signer-title" name="signer_title" placeholder="例如：财务总监 / 采购经理">
        </div>
      </div>
      <div>
        <label for="signer-statement">签认确认语</label>
        <input id="signer-statement" name="statement" value="已核对本单据全部明细无误，确认签认生效。">
      </div>
      <div><button type="submit" class="btn-success">一键电子签认并锁定单据</button></div>
      <div id="signoff-msg" class="msg"></div>
    </form>
    {{end}}
  </div>

  <div class="footer">免登录外部安全对账页 · 所有内部保密字段已自动物理剥离</div>
</div>
{{if not .View.Locked}}
<script>
(function(){
  var params = new URLSearchParams(window.location.search);
  var token = params.get("token") || "";
  function bindForm(formId, endpoint, msgId) {
    var form = document.getElementById(formId);
    if (!form) return;
    form.addEventListener("submit", function(ev) {
      ev.preventDefault();
      var fd = new FormData(form);
      var payload = {};
      fd.forEach(function(v, k){ payload[k] = v; });
      var msg = document.getElementById(msgId);
      msg.textContent = "提交中...";
      fetch(endpoint, {
        method: "POST",
        headers: { "Content-Type": "application/json", "X-Portal-Token": token },
        body: JSON.stringify(payload)
      }).then(function(r){ return r.json().then(function(d){ return {ok: r.ok, data: d}; }); })
      .then(function(res){
        if (res.ok) {
          msg.textContent = "已提交成功，正在刷新...";
          window.location.reload();
        } else {
          msg.textContent = "提交失败：" + (res.data && res.data.error ? res.data.error : "请检查填写内容");
        }
      }).catch(function(){ msg.textContent = "网络异常，请稍后重试。"; });
    });
  }
  var basePath = window.location.pathname.replace(/\/+$/, "").replace(/\/(portal|p|view)$/, "");
  bindForm("dispute-form", basePath + "/api/disputes", "dispute-msg");
  bindForm("comment-form", basePath + "/api/comments", "comment-msg");
  bindForm("signoff-form", basePath + "/api/signoff", "signoff-msg");
})();
</script>
{{end}}
</body>
</html>`

const portalErrorTemplateHTML = `<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>{{.Title}}</title>
<style>
  body { margin: 0; font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", "PingFang SC", sans-serif; background: #f8fafc; color: #0f172a; display: flex; min-height: 100vh; align-items: center; justify-content: center; padding: 20px; }
  .box { max-width: 460px; width: 100%; background: #fff; border: 1px solid #e2e8f0; border-radius: 12px; padding: 24px; text-align: center; }
  .code { font-size: 32px; font-weight: 700; color: #b91c1c; margin-bottom: 6px; }
  h1 { margin: 0 0 8px; font-size: 18px; }
  p { margin: 0; color: #475569; font-size: 14px; }
</style>
</head>
<body>
  <div class="box">
    <div class="code">{{.Code}}</div>
    <h1>{{.Title}}</h1>
    <p>{{.Message}}</p>
  </div>
</body>
</html>`

// ensure unused import guard if strings used later
var _ = strings.TrimSpace
