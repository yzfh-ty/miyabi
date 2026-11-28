package api

import (
	"context"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/ppxb/miyabi/internal/library"
)

type LocalScheduleManager interface {
	Config(context.Context) (library.LocalScanSchedule, error)
	Update(context.Context, library.LocalScanSchedule) error
}

func localScheduleGet(s LocalScheduleManager) gin.HandlerFunc {
	return func(c *gin.Context) { cfg, err := s.Config(c.Request.Context()); respond(c, cfg, err) }
}
func localSchedulePut(s LocalScheduleManager) gin.HandlerFunc {
	return func(c *gin.Context) {
		cfg, ok := bindJSON[library.LocalScanSchedule](c)
		if !ok {
			return
		}
		err := s.Update(c.Request.Context(), cfg)
		respond(c, cfg, err)
	}
}
func localSchedulePage(c *gin.Context) {
	c.Data(http.StatusOK, "text/html; charset=utf-8", []byte(localScheduleHTML))
}

const localScheduleHTML = `<!doctype html><html lang="zh-CN"><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>本地目录定时扫描 · Miyabi</title>
<style>body{font:16px system-ui;background:#111827;color:#e5e7eb;margin:0}main{max-width:620px;margin:8vh auto;padding:28px;background:#1f2937;border-radius:16px}a{color:#93c5fd}label{display:block;margin:24px 0}input[type=number]{font:inherit;width:120px;padding:8px;border-radius:6px}button{font:inherit;padding:10px 22px;border:0;border-radius:8px;background:#93c5fd;color:#111827;cursor:pointer}p{line-height:1.7}#status{white-space:pre-wrap}</style>
<main><a href="/settings/data">返回 Miyabi 设置</a><h1>本地目录定时扫描</h1><p>只扫描源管理中已启用的本地目录，发现新增 STRM 并入库。普通扫描不会重复搜索已有影片的字幕。</p>
<form id="form"><label><input id="enabled" type="checkbox"> 启用定时扫描</label><label>扫描间隔（分钟） <input id="interval" type="number" min="1" max="10080" required></label><button id="save" disabled>保存设置</button></form><p>字幕仅在首次入库、重建或手动操作时触发。网络失败或未找到字幕后，不会定时重复搜索。</p><p id="status" role="status">正在读取设置…</p></main>
<script>
const enabled=document.getElementById('enabled'),interval=document.getElementById('interval'),status=document.getElementById('status'),save=document.getElementById('save');
async function request(options){const r=await fetch('/api/settings/local-scan',options);if(r.status===401)throw Error('请先返回 Miyabi 登录，再打开此页面');const d=await r.json();if(!r.ok)throw Error(d.message||d.error||'保存失败');return d}
request().then(d=>{enabled.checked=d.enabled;interval.value=d.interval_minutes;save.disabled=false;status.textContent='设置已读取'}).catch(e=>status.textContent=e.message);
document.getElementById('form').onsubmit=async e=>{e.preventDefault();save.disabled=true;try{await request({method:'PUT',headers:{'Content-Type':'application/json'},body:JSON.stringify({enabled:enabled.checked,interval_minutes:Number(interval.value)})});status.textContent=enabled.checked?'已保存，每 '+interval.value+' 分钟扫描一次。下一次扫描从现在开始计时。':'已保存，定时扫描已关闭。'}catch(e){status.textContent=e.message}finally{save.disabled=false}};
</script></html>`
