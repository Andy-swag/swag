/* Swag — Theme skins (Slam Dunk Shohoku #10 / Sakura) & customizable background wallpaper */
(() => {
  "use strict";

  const STORE_KEY = "swag.wallpaper.v2";
  const LEGACY_KEY = "swag.wallpaper.v1";
  const PRESET_SLAMDUNK = "/wallpaper-slamdunk.jpg";
  const PRESET_SAKURA = "/wallpaper-sakura.jpg";
  const DEFAULTS = { skin: "slamdunk", mode: "slamdunk", src: PRESET_SLAMDUNK, opacity: 34, blur: 0 };

  function loadCfg() {
    try {
      const raw = JSON.parse(localStorage.getItem(STORE_KEY) || "null");
      if (raw && typeof raw === "object") {
        const skin = raw.skin === "sakura" ? "sakura" : "slamdunk";
        const mode = (raw.mode === "slamdunk" || raw.mode === "sakura" || raw.mode === "custom" || raw.mode === "none")
          ? raw.mode
          : (skin === "slamdunk" ? "slamdunk" : "sakura");
        const fallbackSrc = mode === "slamdunk" ? PRESET_SLAMDUNK : mode === "sakura" ? PRESET_SAKURA : "";
        const src = typeof raw.src === "string" && raw.src ? raw.src : fallbackSrc;
        const opacity = Number.isFinite(+raw.opacity) ? Math.max(0, Math.min(100, Math.round(+raw.opacity))) : DEFAULTS.opacity;
        const blur = Number.isFinite(+raw.blur) ? Math.max(0, Math.min(16, Math.round(+raw.blur))) : DEFAULTS.blur;
        return { skin, mode, src, opacity, blur };
      }
      // Migrate v1 user custom/none choices while upgrading default sakura users to Slam Dunk.
      const legacy = JSON.parse(localStorage.getItem(LEGACY_KEY) || "null");
      if (legacy && typeof legacy === "object" && (legacy.mode === "custom" || legacy.mode === "none")) {
        return {
          skin: "slamdunk",
          mode: legacy.mode,
          src: typeof legacy.src === "string" ? legacy.src : "",
          opacity: Number.isFinite(+legacy.opacity) ? Math.max(0, Math.min(100, Math.round(+legacy.opacity))) : DEFAULTS.opacity,
          blur: Number.isFinite(+legacy.blur) ? Math.max(0, Math.min(16, Math.round(+legacy.blur))) : DEFAULTS.blur,
        };
      }
    } catch {}
    return { ...DEFAULTS };
  }

  function saveCfg(cfg) {
    try {
      localStorage.setItem(STORE_KEY, JSON.stringify(cfg));
    } catch {
      return false;
    }
    return true;
  }

  function ensureLayer() {
    const main = document.querySelector("main.main");
    if (!main) return null;
    let layer = document.getElementById("swag-bg-layer");
    if (!layer) {
      layer = document.createElement("div");
      layer.id = "swag-bg-layer";
      layer.setAttribute("aria-hidden", "true");
      main.prepend(layer);
    }
    return layer;
  }

  function ensureJerseyBadge() {
    const brand = document.querySelector(".side-head .brand");
    if (!brand || brand.querySelector(".sd-jersey")) return;
    const badge = document.createElement("span");
    badge.className = "sd-jersey";
    badge.title = "湘北 #10 · 灌篮高手主题";
    badge.textContent = "#10";
    brand.appendChild(badge);
  }

  function presetUrl(mode) {
    if (mode === "slamdunk") return PRESET_SLAMDUNK;
    if (mode === "sakura") return PRESET_SAKURA;
    return "";
  }

  function apply(cfg = loadCfg()) {
    const layer = ensureLayer();
    ensureJerseyBadge();
    const root = document.documentElement;
    root.dataset.skin = cfg.skin === "sakura" ? "sakura" : "slamdunk";
    const url = cfg.mode === "custom" ? (cfg.src || "").trim() : presetUrl(cfg.mode);
    const active = !!url && cfg.opacity > 0;
    root.dataset.wp = active ? "1" : "0";
    root.dataset.wpMode = active ? cfg.mode : "none";
    if (!layer) return;
    if (!active) {
      layer.style.backgroundImage = "";
      layer.style.opacity = "0";
      layer.style.filter = "";
      layer.style.transform = "";
      return;
    }
    const safeUrl = url.replace(/["\\]/g, "\\$&");
    layer.style.backgroundImage = `url("${safeUrl}")`;
    layer.style.opacity = String(cfg.opacity / 100);
    layer.style.setProperty("--wp-blur", cfg.blur > 0 ? `${cfg.blur}px` : "0px");
    layer.style.transform = cfg.blur > 0 ? "scale(1.03)" : "";
  }

  function compressImage(file) {
    return new Promise((resolve, reject) => {
      const reader = new FileReader();
      reader.onerror = () => reject(new Error("读取图片失败"));
      reader.onload = () => {
        const img = new Image();
        img.onerror = () => reject(new Error("无法解析该图片格式"));
        img.onload = () => {
          const maxW = 1920, maxH = 1080;
          let w = img.naturalWidth || img.width, h = img.naturalHeight || img.height;
          const ratio = Math.min(1, maxW / w, maxH / h);
          w = Math.max(1, Math.round(w * ratio));
          h = Math.max(1, Math.round(h * ratio));
          const cv = document.createElement("canvas");
          cv.width = w;
          cv.height = h;
          cv.getContext("2d").drawImage(img, 0, 0, w, h);
          try {
            resolve(cv.toDataURL("image/jpeg", 0.84));
          } catch (e) {
            reject(e);
          }
        };
        img.src = String(reader.result || "");
      };
      reader.readAsDataURL(file);
    });
  }

  function mountPrefs(cardEl) {
    if (!cardEl || cardEl.querySelector(".wp-prefs")) return;
    let cfg = loadCfg();
    const wrap = document.createElement("div");
    wrap.className = "wp-prefs";

    const render = () => {
      const showDetail = cfg.mode !== "none";
      const showCustom = cfg.mode === "custom";
      const customIsUrl = showCustom && /^https?:|^\/|^data:/.test(cfg.src || "");
      const urlPlaceholder = cfg.src && cfg.src.startsWith("data:") ? "已加载本地图片（可重新选择或粘贴 URL 替换）" : "粘贴图片链接 https://… 或选择本地图片";
      wrap.innerHTML = `
        <div class="pref">
          <div class="pl"><b>视觉风格</b><small>湘北 #10 红黑球衣漫画质感，或切回柔和樱花风</small></div>
          <div class="seg" data-wp-skin>
            <button type="button" data-s="slamdunk" class="${cfg.skin === "slamdunk" ? "on" : ""}">湘北 #10</button>
            <button type="button" data-s="sakura" class="${cfg.skin === "sakura" ? "on" : ""}">樱花默认</button>
          </div>
        </div>
        <div class="pref">
          <div class="pl"><b>背景图</b><small>为对话区叠一层淡彩底图，左侧留白不挡字</small></div>
          <div class="seg" data-wp-mode>
            <button type="button" data-m="slamdunk" class="${cfg.mode === "slamdunk" ? "on" : ""}">灌篮高手</button>
            <button type="button" data-m="sakura" class="${cfg.mode === "sakura" ? "on" : ""}">樱花素描</button>
            <button type="button" data-m="custom" class="${cfg.mode === "custom" ? "on" : ""}">自定义</button>
            <button type="button" data-m="none" class="${cfg.mode === "none" ? "on" : ""}">无</button>
          </div>
        </div>
        ${showCustom ? `<div class="pref wp-custom-row">
          <div class="wp-url-bar">
            <input type="text" class="wp-url-in" placeholder="${urlPlaceholder}" value="${cfg.src && !cfg.src.startsWith("data:") ? cfg.src.replace(/"/g, "&quot;") : ""}">
            <button type="button" class="btn small" data-wp-apply>应用</button>
            <label class="btn small wp-file-btn">选本地图<input type="file" accept="image/*" hidden></label>
          </div>
          ${customIsUrl ? "" : `<small class="muted">请选择本地图片或输入图片 URL</small>`}
        </div>` : ""}
        ${showDetail ? `<div class="pref">
          <div class="pl"><b>背景透明度</b><small>推荐 20% – 38%，文字更清晰</small></div>
          <div class="wp-range-wrap">
            <input type="range" class="wp-range" data-wp-opacity min="0" max="100" step="1" value="${cfg.opacity}">
            <span class="wp-val" data-wp-opacity-val>${cfg.opacity}%</span>
          </div>
        </div>
        <div class="pref">
          <div class="pl"><b>背景模糊</b><small>适度柔化细节，突出对话文字</small></div>
          <div class="wp-range-wrap">
            <input type="range" class="wp-range" data-wp-blur min="0" max="16" step="1" value="${cfg.blur}">
            <span class="wp-val" data-wp-blur-val>${cfg.blur}px</span>
          </div>
        </div>` : ""}
      `;
    };

    wrap.addEventListener("click", (ev) => {
      const sBtn = ev.target.closest("[data-wp-skin] button[data-s]");
      if (sBtn) {
        const s = sBtn.dataset.s === "sakura" ? "sakura" : "slamdunk";
        const nextMode = (cfg.mode === "slamdunk" || cfg.mode === "sakura") ? s : cfg.mode;
        cfg = { ...cfg, skin: s, mode: nextMode, src: nextMode === "custom" ? cfg.src : presetUrl(nextMode) };
        saveCfg(cfg);
        apply(cfg);
        render();
        return;
      }
      const mBtn = ev.target.closest("[data-wp-mode] button[data-m]");
      if (mBtn) {
        const m = mBtn.dataset.m;
        const isPreset = cfg.src === PRESET_SAKURA || cfg.src === PRESET_SLAMDUNK;
        cfg = { ...cfg, mode: m, src: m === "custom" ? (isPreset ? "" : cfg.src) : presetUrl(m) };
        saveCfg(cfg);
        apply(cfg);
        render();
        return;
      }
      if (ev.target.closest("[data-wp-apply]")) {
        const val = (wrap.querySelector(".wp-url-in")?.value || "").trim();
        if (!val) return;
        cfg = { ...cfg, mode: "custom", src: val };
        saveCfg(cfg);
        apply(cfg);
        render();
      }
    });

    wrap.addEventListener("input", (ev) => {
      const t = ev.target;
      if (t.matches("[data-wp-opacity]")) {
        cfg.opacity = +t.value;
        const lbl = wrap.querySelector("[data-wp-opacity-val]");
        if (lbl) lbl.textContent = `${cfg.opacity}%`;
        saveCfg(cfg);
        apply(cfg);
      } else if (t.matches("[data-wp-blur]")) {
        cfg.blur = +t.value;
        const lbl = wrap.querySelector("[data-wp-blur-val]");
        if (lbl) lbl.textContent = `${cfg.blur}px`;
        saveCfg(cfg);
        apply(cfg);
      }
    });

    wrap.addEventListener("change", async (ev) => {
      const file = ev.target?.files?.[0];
      if (!file) return;
      try {
        const dataUrl = await compressImage(file);
        cfg = { ...cfg, mode: "custom", src: dataUrl };
        if (!saveCfg(cfg)) {
          alert("图片太大，超出浏览器本地存储空间，请换一张小一点的图片或使用图片链接。");
          return;
        }
        apply(cfg);
        render();
      } catch (err) {
        alert(err.message || "加载图片失败");
      }
    });

    render();
    cardEl.appendChild(wrap);
  }

  window.addEventListener("storage", (ev) => {
    if (!ev.key || ev.key === STORE_KEY) apply();
  });

  if (document.readyState === "loading") {
    document.addEventListener("DOMContentLoaded", () => apply());
  } else {
    apply();
  }

  window.SwagWallpaper = { apply, mountPrefs, loadCfg };
})();
