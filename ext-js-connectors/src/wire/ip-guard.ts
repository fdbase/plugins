// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd.
// Licensed under the Apache License, Version 2.0.

import net from "node:net";

export function normalizeHost(rawHost: string): string {
  let host = rawHost.trim().toLowerCase();
  if (host.startsWith("[") && host.endsWith("]")) {
    host = host.slice(1, -1);
  }
  const zoneIdx = host.indexOf("%");
  if (zoneIdx >= 0) {
    host = host.slice(0, zoneIdx);
  }
  return host.replace(/\.+$/, "");
}

export function parseIpv4ToUint32(ip: string): number | null {
  const parts = ip.split(".");
  if (parts.length !== 4) {
    return null;
  }
  let acc = 0;
  for (const part of parts) {
    if (!/^\d+$/.test(part)) {
      return null;
    }
    const n = Number(part);
    if (!Number.isInteger(n) || n < 0 || n > 255) {
      return null;
    }
    acc = (acc << 8) | n;
  }
  return acc >>> 0;
}

function uint32ToIpv4(v: number): string {
  return `${(v >>> 24) & 0xff}.${(v >>> 16) & 0xff}.${(v >>> 8) & 0xff}.${v & 0xff}`;
}

function ipv4InCidr(ipUint: number, base: string, prefixLen: number): boolean {
  const baseUint = parseIpv4ToUint32(base);
  if (baseUint === null) {
    return false;
  }
  const mask = prefixLen === 0 ? 0 : (~0 << (32 - prefixLen)) >>> 0;
  return (ipUint & mask) === (baseUint & mask);
}

/**
 * Expands any valid IPv6 string (compressed ::, leading zeros, or embedded
 * dotted IPv4 tail) into exactly 8 canonical 16-bit hextets.
 */
export function parseIpv6ToHextets(rawIp: string): number[] | null {
  const ip = normalizeHost(rawIp);
  if (!ip || net.isIP(ip) !== 6) {
    return null;
  }

  // Convert trailing dotted-quad IPv4 (e.g. ::ffff:127.0.0.1 or 64:ff9b::169.254.169.254)
  // into two hex groups before splitting.
  let work = ip;
  const lastColon = work.lastIndexOf(":");
  if (lastColon >= 0 && work.slice(lastColon + 1).includes(".")) {
    const v4 = parseIpv4ToUint32(work.slice(lastColon + 1));
    if (v4 === null) {
      return null;
    }
    const hi = ((v4 >>> 16) & 0xffff).toString(16);
    const lo = (v4 & 0xffff).toString(16);
    work = `${work.slice(0, lastColon + 1)}${hi}:${lo}`;
  }

  const doubleColonParts = work.split("::");
  if (doubleColonParts.length > 2) {
    return null;
  }

  const parseSide = (side: string): number[] | null => {
    if (!side) return [];
    const groups = side.split(":");
    const nums: number[] = [];
    for (const g of groups) {
      if (!/^[0-9a-f]{1,4}$/i.test(g)) {
        return null;
      }
      nums.push(Number.parseInt(g, 16));
    }
    return nums;
  };

  if (doubleColonParts.length === 1) {
    const groups = parseSide(doubleColonParts[0]!);
    return groups && groups.length === 8 ? groups : null;
  }

  const left = parseSide(doubleColonParts[0]!);
  const right = parseSide(doubleColonParts[1]!);
  if (!left || !right) {
    return null;
  }
  const missing = 8 - (left.length + right.length);
  if (missing < 1) {
    return null;
  }
  return [...left, ...Array<number>(missing).fill(0), ...right];
}

function classifyIpv4Uint32(v: number): string | null {
  if (ipv4InCidr(v, "127.0.0.0", 8)) return "loopback 127.0.0.0/8";
  if (ipv4InCidr(v, "169.254.0.0", 16)) return "link-local / cloud metadata 169.254.0.0/16";
  if (ipv4InCidr(v, "10.0.0.0", 8)) return "RFC1918 private 10.0.0.0/8";
  if (ipv4InCidr(v, "172.16.0.0", 12)) return "RFC1918 private 172.16.0.0/12";
  if (ipv4InCidr(v, "192.168.0.0", 16)) return "RFC1918 private 192.168.0.0/16";
  if (ipv4InCidr(v, "0.0.0.0", 8)) return "unspecified 0.0.0.0/8";
  if (ipv4InCidr(v, "100.64.0.0", 10)) return "CGNAT 100.64.0.0/10";
  if (ipv4InCidr(v, "192.0.0.0", 24)) return "IETF protocol assignments 192.0.0.0/24";
  if (ipv4InCidr(v, "198.18.0.0", 15)) return "benchmarking 198.18.0.0/15";
  if (ipv4InCidr(v, "224.0.0.0", 4) || ipv4InCidr(v, "240.0.0.0", 4)) return "multicast/reserved IPv4";
  return null;
}

/**
 * Checks whether an IPv4 or IPv6 literal belongs to a private, loopback,
 * link-local, site-local, cloud-metadata, NAT64/mapped/compatible/translated,
 * 6to4, Teredo, ULA, CGNAT, or reserved network range.
 */
export function classifyBlockedIp(rawIp: string): string | null {
  const ip = normalizeHost(rawIp);
  const ipVersion = net.isIP(ip);

  if (ipVersion === 4) {
    const v = parseIpv4ToUint32(ip);
    return v === null ? "invalid IPv4 literal" : classifyIpv4Uint32(v);
  }

  if (ipVersion === 6) {
    const h = parseIpv6ToHextets(ip);
    if (!h) {
      return "invalid IPv6 literal";
    }
    const [h0, h1, h2, h3, h4, h5, h6, h7] = h as [
      number, number, number, number, number, number, number, number,
    ];
    const isAllZeroPrefix6 = h0 === 0 && h1 === 0 && h2 === 0 && h3 === 0 && h4 === 0 && h5 === 0;
    const tailV4 = ((h6 << 16) | h7) >>> 0;

    // :: (unspecified) and ::1 (loopback) — covers 0::1, ::0:1, 0:0:0:0:0:0:0:1
    if (isAllZeroPrefix6 && h6 === 0 && h7 === 0) return "IPv6 unspecified ::";
    if (isAllZeroPrefix6 && h6 === 0 && h7 === 1) return "IPv6 loopback ::1";

    // IPv4-compatible deprecated ::/96 (e.g. ::169.254.169.254, ::127.0.0.1)
    if (isAllZeroPrefix6) {
      const inner = classifyIpv4Uint32(tailV4);
      return inner
        ? `IPv4-compatible IPv6 (${uint32ToIpv4(tailV4)}: ${inner})`
        : "deprecated IPv4-compatible IPv6 ::/96";
    }

    // IPv4-mapped ::ffff:0:0/96 (e.g. 0:0:0:0:0:ffff:127.0.0.1, ::ffff:7f00:1)
    if (h0 === 0 && h1 === 0 && h2 === 0 && h3 === 0 && h4 === 0 && h5 === 0xffff) {
      const inner = classifyIpv4Uint32(tailV4);
      return inner ? `IPv4-mapped IPv6 (${uint32ToIpv4(tailV4)}: ${inner})` : null;
    }

    // IPv4-translated ::ffff:0:0:0/96 (RFC 2765 SIIT: 0:0:0:0:ffff:0:w1:w2)
    if (h0 === 0 && h1 === 0 && h2 === 0 && h3 === 0 && h4 === 0xffff && h5 === 0) {
      const inner = classifyIpv4Uint32(tailV4);
      return inner ? `IPv4-translated IPv6 (${uint32ToIpv4(tailV4)}: ${inner})` : null;
    }

    // NAT64 well-known prefix 64:ff9b::/96 (RFC 6052) and local-use 64:ff9b:1::/48 (RFC 8215)
    if (h0 === 0x0064 && h1 === 0xff9b) {
      if (h2 === 0x0001) {
        return "NAT64 local-use 64:ff9b:1::/48";
      }
      if (h2 === 0 && h3 === 0 && h4 === 0 && h5 === 0) {
        const inner = classifyIpv4Uint32(tailV4);
        return inner ? `NAT64 IPv6 (${uint32ToIpv4(tailV4)}: ${inner})` : null;
      }
    }

    // 6to4 2002::/16 carries embedded IPv4 in hextets h1..h2
    if (h0 === 0x2002) {
      const embeddedV4 = ((h1 << 16) | h2) >>> 0;
      const inner = classifyIpv4Uint32(embeddedV4);
      return inner ? `6to4 IPv6 (${uint32ToIpv4(embeddedV4)}: ${inner})` : null;
    }

    // Teredo 2001:0000::/32
    if (h0 === 0x2001 && h1 === 0x0000) {
      return "Teredo tunneling 2001:0000::/32";
    }

    // Discard 0100::/64 and Documentation 2001:db8::/32
    if (h0 === 0x0100 && h1 === 0 && h2 === 0 && h3 === 0) return "IPv6 discard prefix 0100::/64";
    if (h0 === 0x2001 && h1 === 0x0db8) return "IPv6 documentation 2001:db8::/32";

    // ULA fc00::/7, Link-local fe80::/10, Site-local fec0::/10, Multicast ff00::/8
    if ((h0 & 0xfe00) === 0xfc00) return "IPv6 unique local fc00::/7";
    if ((h0 & 0xffc0) === 0xfe80) return "IPv6 link-local fe80::/10";
    if ((h0 & 0xffc0) === 0xfec0) return "IPv6 site-local fec0::/10";
    if ((h0 & 0xff00) === 0xff00) return "IPv6 multicast ff00::/8";
    return null;
  }

  return null;
}
