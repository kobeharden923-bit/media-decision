// Old Android WebView fallback for mygo's document-start body shim.
// When DOCUMENT_START_SCRIPT is unavailable (e.g. WebView 87), the native
// shouldInterceptRequest path receives no POST/PUT body. Move fetch/XHR bodies
// aside through mygoAndroid.putBody and tag the request with X-MyGo-Body.
// Keep this file in ES2017-safe syntax (no optional chaining / nullish
// coalescing) so WebView 66-87 parses it without SyntaxError.
(function () {
  'use strict';
  if (!window.mygoAndroid || typeof window.mygoAndroid.putBody !== 'function' || window.__mygoBodies) return;
  window.__mygoBodies = true;

  var BODY_HEADER = 'X-MyGo-Body';

  function appUrl(raw) {
    try {
      var u = new URL(raw, window.location.href);
      return u.protocol === 'https:' && u.hostname.endsWith('.localhost');
    } catch (e) {
      return false;
    }
  }

  function bytesToBase64(buf) {
    var bytes = buf instanceof Uint8Array ? buf : new Uint8Array(buf);
    var s = '';
    for (var i = 0; i < bytes.length; i += 0x8000) {
      s += String.fromCharCode.apply(null, bytes.subarray(i, i + 0x8000));
    }
    return btoa(s);
  }

  function put(buf) {
    var id = Date.now().toString(36) + Math.random().toString(36).slice(2);
    window.mygoAndroid.putBody(id, bytesToBase64(buf));
    return id;
  }

  function readBlob(blob) {
    return new Promise(function (resolve, reject) {
      if (typeof FileReader !== 'undefined') {
        var reader = new FileReader();
        reader.onload = function () { resolve(reader.result); };
        reader.onerror = function () { reject(reader.error || new Error('read blob failed')); };
        reader.readAsArrayBuffer(blob);
        return;
      }
      if (blob && typeof blob.arrayBuffer === 'function') {
        blob.arrayBuffer().then(resolve, reject);
        return;
      }
      reject(new Error('cannot read blob'));
    });
  }

  function fallbackBytes(body) {
    if (body instanceof ArrayBuffer) return Promise.resolve(body);
    if (ArrayBuffer.isView(body)) {
      return Promise.resolve(body.buffer.slice(body.byteOffset, body.byteOffset + body.byteLength));
    }
    return new Response(body).arrayBuffer().then(function (buf) {
      if (buf && buf.byteLength > 0) return buf;
      if (typeof Blob !== 'undefined' && body instanceof Blob) {
        return readBlob(body);
      }
      return buf;
    });
  }

  var fetch0 = window.fetch;
  if (typeof fetch0 === 'function') {
    window.fetch = async function (input, init) {
      var req = new Request(input, init);
      var hasInitBody = Boolean(init && init.body !== undefined && init.body !== null);
      var hasInputBody = Boolean(typeof Request !== 'undefined' && input instanceof Request && input.body != null);
      var hasBody = hasInitBody || hasInputBody;
      var method = String(req.method || 'GET').toUpperCase();
      if (!appUrl(req.url) || method === 'GET' || method === 'HEAD' || !hasBody) {
        return fetch0.call(this, input, init);
      }
      var headers = new Headers(req.headers);
      var buf = null;
      try {
        buf = await req.arrayBuffer();
      } catch (e) {
        buf = null;
      }
      if ((!buf || buf.byteLength === 0) && hasInitBody) {
        buf = await fallbackBytes(init.body);
      } else if (!buf) {
        buf = new ArrayBuffer(0);
      }
      headers.set(BODY_HEADER, put(buf));
      return fetch0.call(this, req.url, {
        method: req.method,
        headers: headers,
        credentials: req.credentials,
        cache: req.cache,
        redirect: req.redirect,
        referrer: req.referrer,
        signal: req.signal,
        mode: req.mode
      });
    };
  }

  var open0 = XMLHttpRequest.prototype.open;
  var send0 = XMLHttpRequest.prototype.send;
  XMLHttpRequest.prototype.open = function (method, url, asyncFlag) {
    this.__mygoBodyRequest = {
      method: String(method).toUpperCase(),
      url: String(url),
      async: asyncFlag !== false
    };
    return open0.apply(this, arguments);
  };
  XMLHttpRequest.prototype.send = function (body) {
    var self = this;
    var meta = self.__mygoBodyRequest;
    if (!meta || !meta.async || body == null || meta.method === 'GET' || meta.method === 'HEAD' || !appUrl(meta.url)) {
      return send0.call(self, body);
    }
    var response = new Response(body);
    var type = response.headers.get('content-type');
    response.arrayBuffer().then(function (buf) {
      if (buf && buf.byteLength === 0 && body != null) {
        return fallbackBytes(body).then(function (fallback) {
          return (fallback && fallback.byteLength > 0) ? fallback : buf;
        });
      }
      return buf;
    }).then(function (buf) {
      if (type) {
        try { self.setRequestHeader('Content-Type', type); } catch (e) {}
      }
      self.setRequestHeader(BODY_HEADER, put(buf));
      send0.call(self);
    }).catch(function () {
      try { send0.call(self, body); } catch (e) {}
    });
  };
})();
