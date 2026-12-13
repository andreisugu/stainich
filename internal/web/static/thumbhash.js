/*
 * ThumbHash decoder — browser-ready port of Evan Wallace's reference
 * implementation (https://github.com/evanw/thumbhash).
 *
 * Stainich stores Immich-compatible base64 ThumbHashes. This file is deliberately
 * plain global JavaScript (no ESM, no bundler): index.html loads it before
 * app.js and the gallery renders instant blurred placeholders with it.
 */
(function (global) {
  'use strict';

  /**
   * Decodes a ThumbHash to an RGBA image. RGB is not premultiplied by A.
   *
   * @param {Uint8Array} hash The bytes of the ThumbHash.
   * @returns {{w:number,h:number,rgba:Uint8Array}} The rendered placeholder.
   */
  function thumbHashToRGBA(hash) {
    var PI = Math.PI, min = Math.min, max = Math.max, cos = Math.cos, round = Math.round;
    if (!hash || hash.length < 5) throw new Error('ThumbHash: expected at least 5 bytes');

    // Read the constants
    var header24 = hash[0] | (hash[1] << 8) | (hash[2] << 16);
    var header16 = hash[3] | (hash[4] << 8);
    var l_dc = (header24 & 63) / 63;
    var p_dc = ((header24 >> 6) & 63) / 31.5 - 1;
    var q_dc = ((header24 >> 12) & 63) / 31.5 - 1;
    var l_scale = ((header24 >> 18) & 31) / 31;
    var hasAlpha = header24 >> 23;
    var p_scale = ((header16 >> 3) & 63) / 63;
    var q_scale = ((header16 >> 9) & 63) / 63;
    var isLandscape = header16 >> 15;
    var lx = max(3, isLandscape ? (hasAlpha ? 5 : 7) : header16 & 7);
    var ly = max(3, isLandscape ? header16 & 7 : (hasAlpha ? 5 : 7));
    var a_dc = hasAlpha ? (hash[5] & 15) / 15 : 1;
    var a_scale = (hash[5] >> 4) / 15;

    // Read the varying factors (boost saturation by 1.25x to compensate for quantization)
    var ac_start = hasAlpha ? 6 : 5;
    var ac_index = 0;
    function decodeChannel(nx, ny, scale) {
      var ac = [];
      for (var cy = 0; cy < ny; cy++) {
        for (var cx = cy ? 0 : 1; cx * ny < nx * (ny - cy); cx++) {
          ac.push((((hash[ac_start + (ac_index >> 1)] >> ((ac_index++ & 1) << 2)) & 15) / 7.5 - 1) * scale);
        }
      }
      return ac;
    }
    var l_ac = decodeChannel(lx, ly, l_scale);
    var p_ac = decodeChannel(3, 3, p_scale * 1.25);
    var q_ac = decodeChannel(3, 3, q_scale * 1.25);
    var a_ac = hasAlpha && decodeChannel(5, 5, a_scale);

    // Decode using the DCT into RGB
    var ratio = thumbHashToApproximateAspectRatio(hash);
    var w = round(ratio > 1 ? 32 : 32 * ratio);
    var h = round(ratio > 1 ? 32 / ratio : 32);
    var rgba = new Uint8Array(w * h * 4), fx = [], fy = [];
    for (var y = 0, i = 0; y < h; y++) {
      for (var x = 0; x < w; x++, i += 4) {
        var l = l_dc, p = p_dc, q = q_dc, a = a_dc;

        // Precompute the coefficients
        for (var cx = 0, n = max(lx, hasAlpha ? 5 : 3); cx < n; cx++) fx[cx] = cos(PI / w * (x + 0.5) * cx);
        for (var cy = 0, m = max(ly, hasAlpha ? 5 : 3); cy < m; cy++) fy[cy] = cos(PI / h * (y + 0.5) * cy);

        // Decode L
        for (var cy2 = 0, j = 0; cy2 < ly; cy2++) {
          for (var cx2 = cy2 ? 0 : 1, fy2 = fy[cy2] * 2; cx2 * ly < lx * (ly - cy2); cx2++, j++) {
            l += l_ac[j] * fx[cx2] * fy2;
          }
        }

        // Decode P and Q
        for (var cy3 = 0, j2 = 0; cy3 < 3; cy3++) {
          for (var cx3 = cy3 ? 0 : 1, fy3 = fy[cy3] * 2; cx3 < 3 - cy3; cx3++, j2++) {
            var f = fx[cx3] * fy3;
            p += p_ac[j2] * f;
            q += q_ac[j2] * f;
          }
        }

        // Decode A
        if (hasAlpha) {
          for (var cy4 = 0, j3 = 0; cy4 < 5; cy4++) {
            for (var cx4 = cy4 ? 0 : 1, fy4 = fy[cy4] * 2; cx4 < 5 - cy4; cx4++, j3++) {
              a += a_ac[j3] * fx[cx4] * fy4;
            }
          }
        }

        // Convert to RGB
        var b = l - 2 / 3 * p;
        var r = (3 * l - b + q) / 2;
        var g = r - q;
        rgba[i] = max(0, 255 * min(1, r));
        rgba[i + 1] = max(0, 255 * min(1, g));
        rgba[i + 2] = max(0, 255 * min(1, b));
        rgba[i + 3] = max(0, 255 * min(1, a));
      }
    }
    return { w: w, h: h, rgba: rgba };
  }

  /**
   * Extracts the average color from a ThumbHash.
   *
   * @param {Uint8Array} hash
   * @returns {{r:number,g:number,b:number,a:number}} RGBA values in 0..1.
   */
  function thumbHashToAverageRGBA(hash) {
    var min = Math.min, max = Math.max;
    var header = hash[0] | (hash[1] << 8) | (hash[2] << 16);
    var l = (header & 63) / 63;
    var p = ((header >> 6) & 63) / 31.5 - 1;
    var q = ((header >> 12) & 63) / 31.5 - 1;
    var hasAlpha = header >> 23;
    var a = hasAlpha ? (hash[5] & 15) / 15 : 1;
    var b = l - 2 / 3 * p;
    var r = (3 * l - b + q) / 2;
    var g = r - q;
    return {
      r: max(0, min(1, r)),
      g: max(0, min(1, g)),
      b: max(0, min(1, b)),
      a: a
    };
  }

  /**
   * Extracts the approximate aspect ratio of the original image.
   *
   * @param {Uint8Array} hash
   * @returns {number} width / height
   */
  function thumbHashToApproximateAspectRatio(hash) {
    var header = hash[3];
    var hasAlpha = hash[2] & 0x80;
    var isLandscape = hash[4] & 0x80;
    var lx = isLandscape ? (hasAlpha ? 5 : 7) : header & 7;
    var ly = isLandscape ? header & 7 : (hasAlpha ? 5 : 7);
    return lx / ly;
  }

  /**
   * Encodes raw RGBA pixels as an uncompressed PNG data URL. This is the exact
   * reference encoder from Evan Wallace's ThumbHash, used only by
   * thumbHashToDataURL for instant placeholders.
   */
  function rgbaToDataURL(w, h, rgba) {
    var row = w * 4 + 1;
    var idat = 6 + h * (5 + row);
    var bytes = [
      137, 80, 78, 71, 13, 10, 26, 10, 0, 0, 0, 13, 73, 72, 68, 82, 0, 0,
      w >> 8, w & 255, 0, 0, h >> 8, h & 255, 8, 6, 0, 0, 0, 0, 0, 0, 0,
      idat >>> 24, (idat >> 16) & 255, (idat >> 8) & 255, idat & 255,
      73, 68, 65, 84, 120, 1
    ];
    var table = [
      0, 498536548, 997073096, 651767980, 1994146192, 1802195444, 1303535960,
      1342533948, -306674912, -267414716, -690576408, -882789492, -1687895376,
      -2032938284, -1609899400, -1111625188
    ];
    var a = 1, b = 0;
    for (var y = 0, i = 0, end = row - 1; y < h; y++, end += row - 1) {
      bytes.push(y + 1 < h ? 0 : 1, row & 255, row >> 8, ~row & 255, (row >> 8) ^ 255, 0);
      for (b = (b + a) % 65521; i < end; i++) {
        var u = rgba[i] & 255;
        bytes.push(u);
        a = (a + u) % 65521;
        b = (b + a) % 65521;
      }
    }
    bytes.push(
      b >> 8, b & 255, a >> 8, a & 255, 0, 0, 0, 0,
      0, 0, 0, 0, 73, 69, 78, 68, 174, 66, 96, 130
    );
    var blocks = [[12, 29], [37, 41 + idat]];
    for (var k = 0; k < blocks.length; k++) {
      var start = blocks[k][0], finish = blocks[k][1];
      var c = ~0;
      for (var p = start; p < finish; p++) {
        c ^= bytes[p];
        c = (c >>> 4) ^ table[c & 15];
        c = (c >>> 4) ^ table[c & 15];
      }
      c = ~c;
      bytes[finish++] = c >>> 24;
      bytes[finish++] = (c >> 16) & 255;
      bytes[finish++] = (c >> 8) & 255;
      bytes[finish++] = c & 255;
    }
    return 'data:image/png;base64,' + btoa(String.fromCharCode.apply(null, bytes));
  }

  /**
   * Decodes a ThumbHash to a PNG data URL.
   *
   * @param {Uint8Array|string} hash ThumbHash bytes, or a base64 ThumbHash string.
   * @returns {string} data:image/png;base64,...
   */
  function thumbHashToDataURL(hash) {
    var bytes = typeof hash === 'string' ? base64ToBytes(hash) : hash;
    var image = thumbHashToRGBA(bytes);
    return rgbaToDataURL(image.w, image.h, image.rgba);
  }

  /**
   * Decodes standard or URL-safe base64 (Immich stores standard base64) into
   * bytes. Whitespace, line breaks and an optional data: prefix are tolerated.
   *
   * @param {string} value
   * @returns {Uint8Array}
   */
  function base64ToBytes(value) {
    var s = String(value == null ? '' : value)
      .replace(/^data:[^,]*,/, '')
      .replace(/-/g, '+')
      .replace(/_/g, '/')
      .replace(/\s+/g, '');
    while (s.length % 4) s += '=';
    var binary = global.atob(s);
    var out = new Uint8Array(binary.length);
    for (var i = 0; i < binary.length; i++) out[i] = binary.charCodeAt(i);
    return out;
  }

  global.ThumbHash = {
    thumbHashToRGBA: thumbHashToRGBA,
    thumbHashToAverageRGBA: thumbHashToAverageRGBA,
    thumbHashToApproximateAspectRatio: thumbHashToApproximateAspectRatio,
    thumbHashToDataURL: thumbHashToDataURL,
    rgbaToDataURL: rgbaToDataURL,
    base64ToBytes: base64ToBytes
  };
})(typeof window !== 'undefined' ? window : globalThis);
