/**
 * FDBase Tencent Meeting Companion — Popup Configuration Controller
 * Apache-2.0 License
 */
(function initFdbaseWemeetPopup(root) {
  "use strict";

  const CONFIG_KEY = "fdbase_companion_config";

  function buildHostPermissionPattern(fdbaseUrl) {
    const parsed = new URL(fdbaseUrl.trim());
    const isLocal = parsed.hostname === "localhost" || parsed.hostname === "127.0.0.1";
    if (parsed.protocol !== "https:" && !(parsed.protocol === "http:" && isLocal)) {
      throw new Error("仅支持 https:// 或本地 http://localhost / http://127.0.0.1");
    }
    return `${parsed.origin}/*`;
  }

  async function requestHostOriginPermission(permissionsApi, originPattern) {
    if (!permissionsApi || typeof permissionsApi.request !== "function") {
      return true;
    }
    const already = typeof permissionsApi.contains === "function"
      ? await permissionsApi.contains({ origins: [originPattern] })
      : false;
    if (already) return true;
    return Boolean(await permissionsApi.request({ origins: [originPattern] }));
  }

  function initPopupDom(doc, chromeApi) {
    const form = doc.getElementById("configForm");
    const urlInput = doc.getElementById("fdbaseUrl");
    const patInput = doc.getElementById("pat");
    const patHint = doc.getElementById("patHint");
    const spaceInput = doc.getElementById("targetSpaceSlug");
    const consentSelect = doc.getElementById("consentMode");
    const retentionSelect = doc.getElementById("retentionPolicy");
    const clearPatBtn = doc.getElementById("clearPatBtn");
    const flushBtn = doc.getElementById("flushBtn");
    const queueLabel = doc.getElementById("queueLabel");
    const statusMsg = doc.getElementById("statusMsg");

    let savedPat = "";

    function setStatus(text, isError) {
      statusMsg.textContent = text;
      statusMsg.className = isError ? "status error" : "status";
    }

    async function loadState() {
      if (!chromeApi || !chromeApi.storage || !chromeApi.storage.local) return;
      const stored = await chromeApi.storage.local.get(CONFIG_KEY);
      const cfg = (stored && stored[CONFIG_KEY]) || {};
      urlInput.value = cfg.fdbaseUrl || "";
      savedPat = cfg.pat || "";
      spaceInput.value = cfg.targetSpaceSlug || "";
      consentSelect.value = cfg.consentMode || "explicit_banner";
      retentionSelect.value = cfg.retentionPolicy || "keep";
      if (savedPat) {
        patHint.textContent = "已配置 PAT（为防回显不展示明文，留空保存将保留原值）。";
      }
      refreshQueueCount();
    }

    function refreshQueueCount() {
      if (!chromeApi || !chromeApi.runtime) return;
      chromeApi.runtime.sendMessage({ type: "GET_QUEUE_STATUS" }, (resp) => {
        const count = resp && typeof resp.count === "number" ? resp.count : 0;
        queueLabel.textContent = `离线重试队列：${count} 条`;
      });
    }

    form.addEventListener("submit", async (e) => {
      e.preventDefault();
      const rawUrl = urlInput.value.trim();
      const nextPat = patInput.value.trim() || savedPat;
      if (!rawUrl) {
        setStatus("请填写 FDBase 服务器地址。", true);
        return;
      }
      if (!nextPat) {
        setStatus("请填写 FDBase 最小权限 PAT。", true);
        return;
      }

      let originPattern;
      try {
        originPattern = buildHostPermissionPattern(rawUrl);
      } catch (err) {
        setStatus(err.message, true);
        return;
      }

      try {
        const granted = await requestHostOriginPermission(chromeApi && chromeApi.permissions, originPattern);
        if (!granted) {
          setStatus(`未获得 ${originPattern} 访问授权，已取消保存。`, true);
          return;
        }
      } catch (permErr) {
        setStatus(`域名授权失败：${permErr.message}`, true);
        return;
      }

      const nextCfg = {
        fdbaseUrl: rawUrl.replace(/\/+$/, ""),
        pat: nextPat,
        targetSpaceSlug: spaceInput.value.trim(),
        consentMode: consentSelect.value,
        retentionPolicy: retentionSelect.value
      };

      await chromeApi.storage.local.set({ [CONFIG_KEY]: nextCfg });
      savedPat = nextPat;
      patInput.value = "";
      patHint.textContent = "已配置 PAT（为防回显不展示明文，留空保存将保留原值）。";
      setStatus(`配置已保存并获得 ${originPattern} 授权。`, false);
    });

    clearPatBtn.addEventListener("click", async () => {
      const stored = await chromeApi.storage.local.get(CONFIG_KEY);
      const cfg = (stored && stored[CONFIG_KEY]) || {};
      delete cfg.pat;
      await chromeApi.storage.local.set({ [CONFIG_KEY]: cfg });
      savedPat = "";
      patInput.value = "";
      patHint.textContent = "PAT 已清除，请重新输入。";
      setStatus("已清除本地保存的 PAT。", false);
    });

    flushBtn.addEventListener("click", () => {
      setStatus("正在尝试发送离线队列…", false);
      chromeApi.runtime.sendMessage({ type: "FLUSH_QUEUE" }, (resp) => {
        if (resp && resp.ok) {
          setStatus(`队列重试完成：成功 ${resp.succeeded} 条，剩余 ${resp.remaining} 条。`, false);
        } else {
          setStatus(`重试失败：${(resp && resp.error) || "未知错误"}`, true);
        }
        refreshQueueCount();
      });
    });

    loadState();
  }

  if (typeof document !== "undefined" && typeof chrome !== "undefined" && typeof module === "undefined") {
    document.addEventListener("DOMContentLoaded", () => initPopupDom(document, chrome));
  }

  if (typeof module !== "undefined" && module.exports) {
    module.exports = {
      CONFIG_KEY,
      buildHostPermissionPattern,
      requestHostOriginPermission,
      initPopupDom
    };
  }
})(typeof globalThis !== "undefined" ? globalThis : this);
