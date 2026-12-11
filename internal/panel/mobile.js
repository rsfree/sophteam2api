'use strict';
/* 移动端交互：抽屉导航的关闭路径。
   打开由 app.js 的 #navBtn 负责（切 body.nav-open），这里只补齐三种关闭方式：
   点遮罩、点任意导航项、视口拉宽回桌面。 */
(function () {
  function close() {
    document.body.classList.remove('nav-open');
    var btn = document.getElementById('navBtn');
    if (btn) btn.setAttribute('aria-expanded', 'false');
  }

  document.addEventListener('click', function (e) {
    if (!document.body.classList.contains('nav-open')) return;
    // 点击抽屉内部不关闭（导航项自己会关）
    var nav = document.getElementById('navDrawer');
    if (nav && nav.contains(e.target)) return;
    // 汉堡按钮自身由 app.js 切换，不重复处理
    if (e.target.closest && e.target.closest('#navBtn')) return;
    close();
  });

  document.addEventListener('keydown', function (e) {
    if (e.key === 'Escape') close();
  });

  window.addEventListener('resize', function () {
    if (window.innerWidth > 900) close();
  });
})();
