(function () {
  'use strict';
  var d = document;
  var reduce = window.matchMedia('(prefers-reduced-motion: reduce)').matches;
  var finePointer = window.matchMedia('(hover: hover) and (pointer: fine)').matches;

  /* Header: glass once scrolled; mobile menu state + close on navigate. */
  var hdr = d.querySelector('.site-header');
  var nav = d.getElementById('site-nav');
  var toggle = d.querySelector('.nav-toggle');
  function syncHeader() { if (hdr) hdr.classList.toggle('is-scrolled', window.scrollY > 12); }
  function syncMenu() {
    if (!hdr || !nav) return;
    var open = nav.classList.contains('open');
    hdr.classList.toggle('is-open', open);
    if (toggle) toggle.setAttribute('aria-expanded', open ? 'true' : 'false');
  }
  if (toggle) toggle.addEventListener('click', function () { setTimeout(syncMenu, 0); });
  if (nav) {
    nav.addEventListener('click', function (e) {
      if (e.target.closest('a')) { nav.classList.remove('open'); syncMenu(); }
    });
    var path = location.pathname.replace(/\/+$/, '') || '/';
    nav.querySelectorAll('a[href]').forEach(function (a) {
      var href = a.getAttribute('href').replace(/\/+$/, '') || '/';
      if (!a.classList.contains('btn') && href === path) a.setAttribute('aria-current', 'page');
    });
  }
  d.addEventListener('keydown', function (e) {
    if (e.key === 'Escape' && nav && nav.classList.contains('open')) { nav.classList.remove('open'); syncMenu(); if (toggle) toggle.focus(); }
  });

  /* Stagger indexes for children of [data-stagger]. */
  d.querySelectorAll('[data-stagger]').forEach(function (group) {
    Array.prototype.forEach.call(group.children, function (el, i) { el.style.setProperty('--i', i % 4); });
  });

  /* Count-up numbers ("123.00"). */
  function countUp(el) {
    var target = parseFloat(el.getAttribute('data-count'));
    if (isNaN(target) || reduce) return;
    var dec = (el.getAttribute('data-count').split('.')[1] || '').length;
    var start = performance.now(), dur = 1100;
    function frame(now) {
      var t = Math.min(1, (now - start) / dur);
      var e = 1 - Math.pow(1 - t, 3);
      el.textContent = (target * e).toFixed(dec);
      if (t < 1) requestAnimationFrame(frame); else el.textContent = el.getAttribute('data-count');
    }
    requestAnimationFrame(frame);
  }

  /* Reveal on scroll. */
  var revealEls = d.querySelectorAll('.reveal');
  function reveal(el) {
    el.classList.add('in');
    el.querySelectorAll('[data-count]').forEach(countUp);
  }
  if (reduce || !('IntersectionObserver' in window)) {
    revealEls.forEach(reveal);
  } else {
    var io = new IntersectionObserver(function (entries) {
      entries.forEach(function (en) {
        if (en.isIntersecting) { reveal(en.target); io.unobserve(en.target); }
      });
    }, { threshold: 0.12, rootMargin: '0px 0px -6% 0px' });
    revealEls.forEach(function (el) { io.observe(el); });
  }

  /* Scroll-driven effects: parallax + how-it-works progress line. */
  var parallax = Array.prototype.slice.call(d.querySelectorAll('[data-parallax]'));
  var howTrack = d.querySelector('.how-track');
  var useParallax = !reduce && window.innerWidth >= 768 && parallax.length > 0;
  var ticking = false;
  function onScrollFrame() {
    ticking = false;
    syncHeader();
    var vh = window.innerHeight;
    if (useParallax) {
      parallax.forEach(function (el) {
        var r = el.getBoundingClientRect();
        if (r.bottom < -200 || r.top > vh + 200) return;
        var speed = parseFloat(el.getAttribute('data-parallax')) || 0.2;
        var offset = (r.top + r.height / 2 - vh / 2) * speed;
        el.style.transform = 'translate3d(0,' + offset.toFixed(1) + 'px,0)';
      });
    }
    if (howTrack) {
      var t = howTrack.getBoundingClientRect();
      var p = (vh * 0.62 - t.top) / t.height;
      howTrack.style.setProperty('--how-p', Math.max(0, Math.min(1, p)).toFixed(3));
    }
  }
  function requestScroll() { if (!ticking) { ticking = true; requestAnimationFrame(onScrollFrame); } }
  window.addEventListener('scroll', requestScroll, { passive: true });
  window.addEventListener('resize', requestScroll, { passive: true });
  onScrollFrame();

  /* Pointer effects (desktop only): hero car tilt, card tilt, spotlight. */
  if (finePointer && !reduce) {
    var hero = d.querySelector('[data-hero]');
    if (hero) {
      hero.addEventListener('pointermove', function (e) {
        var r = hero.getBoundingClientRect();
        hero.style.setProperty('--px', ((e.clientX - r.left) / r.width - 0.5).toFixed(3));
        hero.style.setProperty('--py', ((e.clientY - r.top) / r.height - 0.5).toFixed(3));
      });
      hero.addEventListener('pointerleave', function () { hero.style.setProperty('--px', 0); hero.style.setProperty('--py', 0); });
    }
    d.querySelectorAll('[data-tilt]').forEach(function (card) {
      var max = parseFloat(card.getAttribute('data-tilt')) || 6;
      card.addEventListener('pointermove', function (e) {
        var r = card.getBoundingClientRect();
        var x = (e.clientX - r.left) / r.width, y = (e.clientY - r.top) / r.height;
        card.style.setProperty('--mx', (x * 100).toFixed(1) + '%');
        card.style.setProperty('--my', (y * 100).toFixed(1) + '%');
        card.style.transform = 'perspective(1000px) rotateX(' + ((0.5 - y) * max).toFixed(2) + 'deg) rotateY(' + ((x - 0.5) * max).toFixed(2) + 'deg) translateY(-6px)';
      });
      card.addEventListener('pointerleave', function () { card.style.transform = ''; });
    });
    d.querySelectorAll('[data-spot]').forEach(function (card) {
      card.addEventListener('pointermove', function (e) {
        var r = card.getBoundingClientRect();
        card.style.setProperty('--mx', (e.clientX - r.left) + 'px');
        card.style.setProperty('--my', (e.clientY - r.top) + 'px');
      });
    });
  }

  /* Testimonial carousel. Controls only appear when there is more than one review. */
  d.querySelectorAll('[data-carousel]').forEach(function (root) {
    var slides = root.querySelectorAll('.tst-slide');
    if (!slides.length) return;
    var i = 0, timer = null;
    slides[0].classList.add('is-active');
    if (slides.length < 2) return;
    var ctrl = root.querySelector('.tst-ctrl');
    var dotsWrap = root.querySelector('.tst-dots');
    var dots = [];
    slides.forEach(function (_, n) {
      var b = d.createElement('button');
      b.type = 'button'; b.className = 'tst-dot';
      b.setAttribute('aria-label', 'Show review ' + (n + 1));
      b.addEventListener('click', function () { go(n); restart(); });
      dotsWrap.appendChild(b); dots.push(b);
    });
    function go(n) {
      slides[i].classList.remove('is-active');
      i = (n + slides.length) % slides.length;
      slides[i].classList.add('is-active');
      dots.forEach(function (b, k) { b.setAttribute('aria-current', k === i ? 'true' : 'false'); });
    }
    function restart() { clearInterval(timer); if (!reduce) timer = setInterval(function () { go(i + 1); }, 7000); }
    root.querySelector('[data-prev]').addEventListener('click', function () { go(i - 1); restart(); });
    root.querySelector('[data-next]').addEventListener('click', function () { go(i + 1); restart(); });
    root.addEventListener('mouseenter', function () { clearInterval(timer); });
    root.addEventListener('mouseleave', restart);
    root.addEventListener('focusin', function () { clearInterval(timer); });
    ctrl.hidden = false;
    go(0); restart();
  });

  /* Page transitions: a progress bar on every navigation, plus a short fade-out
     where the browser lacks cross-document View Transitions. */
  var bar = d.querySelector('.nav-progress');
  var hasVT = 'CSSViewTransitionRule' in window;
  function startProgress() { if (bar) { bar.classList.remove('run'); void bar.offsetWidth; bar.classList.add('run'); } }
  d.addEventListener('click', function (e) {
    var a = e.target.closest('a[href]');
    if (!a || e.defaultPrevented || e.button !== 0 || e.metaKey || e.ctrlKey || e.shiftKey || e.altKey) return;
    if (a.target && a.target !== '_self') return;
    if (a.hasAttribute('download')) return;
    var url = new URL(a.href, location.href);
    if (url.origin !== location.origin) return;
    if (url.pathname === location.pathname && url.search === location.search && url.hash) return;
    if (/^\/(invoices|uploads|admin)\b/.test(url.pathname)) return;
    startProgress();
    if (hasVT || reduce) return;
    e.preventDefault();
    d.body.classList.add('is-leaving');
    setTimeout(function () { location.href = url.href; }, 170);
  });
  d.addEventListener('submit', function (e) { if (!e.defaultPrevented) startProgress(); });
  window.addEventListener('pageshow', function () {
    d.body.classList.remove('is-leaving');
    if (bar) bar.classList.remove('run');
  });
})();
