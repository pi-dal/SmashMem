(async () => {
  try {
    const bridge = globalThis.magpie;
    if (bridge?.ready) {
      const theme = await bridge.ready;
      if (String(theme?.lang || "").toLowerCase().startsWith("zh")) {
        const msg = document.getElementById("boot-msg");
        if (msg) msg.textContent = "正在连接 SmashMem 页面服务…";
      }
      const options = await bridge.options?.get?.().catch(() => ({}));
      const port = Number(options?.pagePort) || 3519;
      const raw = typeof bridge.service === "string" && bridge.service ? bridge.service : `http://127.0.0.1:${port}/`;
      let base = raw;
      try {
        base = new URL(raw, location.href).href;
      } catch {
        base = raw;
      }
      if (!base.endsWith("/")) base += "/";
      location.replace(base);
      return;
    }
    location.replace("http://127.0.0.1:3519/");
  } catch {
    location.replace("http://127.0.0.1:3519/");
  }
})();
