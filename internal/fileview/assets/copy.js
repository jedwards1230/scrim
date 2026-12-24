(function () {
  document.querySelectorAll("pre").forEach(function (pre) {
    var box = document.createElement("div");
    var btn = document.createElement("button");
    box.className = "scrim-copy";
    btn.type = "button";
    btn.textContent = "Copy";
    pre.before(box);
    box.append(pre, btn);
    function done() {
      btn.textContent = "Copied";
      setTimeout(function () { btn.textContent = "Copy"; }, 1500);
    }
    // The clipboard API is refused in some sandboxed frames; selecting the
    // code and copying the selection is not.
    function select() {
      getSelection().selectAllChildren(pre);
      if (document.execCommand("copy")) done();
    }
    btn.onclick = function () {
      if (!navigator.clipboard) return select();
      navigator.clipboard.writeText(pre.textContent.replace(/\n$/, "")).then(done, select);
    };
  });
})();
