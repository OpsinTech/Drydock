import React, { useId } from "react";
import "./home-logo.css";

// Badge geometry mirrors web/favicon.svg so the animated hero and the favicon
// are the same Drydock mark at different sizes.
const dMainPath = "M12.4 25.4V11.4h4.2a7 7 0 0 1 0 14H12.4";
const sparkPath = "M26.2 7.2l.9 1.9 1.9.7-1.9.7-.9 1.9-.9-1.9-1.9-.7 1.9-.7.9-1.9Z";
const sheenPath = "M2 11a9 9 0 0 1 9-9h14a9 9 0 0 1 9 9v3c-6.5 4.2-15.5 6.2-32 4.5V11Z";

export default function HomeLogo() {
  const identity = useId().replaceAll(":", "");
  const baseGrad = `home-logo-base-${identity}`;
  const sheenGrad = `home-logo-sheen-grad-${identity}`;
  const arcGrad = `home-logo-arc-${identity}`;
  const glowFilter = `home-logo-glow-${identity}`;
  const clipId = `home-logo-clip-${identity}`;
  return (
    <div className="home-logo" aria-hidden="true">
      <svg
        className="home-logo-glyph"
        viewBox="0 0 36 36"
        width="64"
        height="64"
        fill="none"
        focusable="false"
      >
        <defs>
          <linearGradient id={baseGrad} x1="4" y1="3" x2="32" y2="33" gradientUnits="userSpaceOnUse">
            <stop stopColor="var(--home-logo-cyan)" />
            <stop offset="0.48" stopColor="var(--home-logo-blue)" />
            <stop offset="1" stopColor="#0958d9" />
          </linearGradient>
          <linearGradient id={sheenGrad} x1="6" y1="3" x2="26" y2="24" gradientUnits="userSpaceOnUse">
            <stop stopColor="#ffffff" stopOpacity="0.34" />
            <stop offset="1" stopColor="#ffffff" stopOpacity="0" />
          </linearGradient>
          <linearGradient id={arcGrad} x1="10" y1="12" x2="25" y2="26" gradientUnits="userSpaceOnUse">
            <stop stopColor="#ffffff" />
            <stop offset="1" stopColor="var(--home-logo-highlight)" />
          </linearGradient>
          <filter
            id={glowFilter}
            x="-40%"
            y="-40%"
            width="180%"
            height="180%"
            colorInterpolationFilters="sRGB"
          >
            <feGaussianBlur stdDeviation="1.15" />
          </filter>
          <clipPath id={clipId}>
            <rect x="2" y="2" width="32" height="32" rx="9" />
          </clipPath>
        </defs>

        <circle className="home-logo-ring home-logo-ring-first" cx="18" cy="18" r="16" stroke="var(--home-logo-blue)" />
        <circle className="home-logo-ring home-logo-ring-second" cx="18" cy="18" r="16" stroke="var(--home-logo-blue)" />

        <g className="home-logo-badge">
          <rect x="2" y="2" width="32" height="32" rx="9" fill={`url(#${baseGrad})`} />
          <path
            className="home-logo-sheen"
            d={sheenPath}
            fill={`url(#${sheenGrad})`}
            clipPath={`url(#${clipId})`}
          />
          <rect x="2.5" y="2.5" width="31" height="31" rx="8.5" stroke="#ffffff" strokeOpacity="0.24" />
        </g>

        <path
          className="home-logo-shadow"
          d={dMainPath}
          pathLength="1"
          stroke="#0b3d91"
          strokeOpacity="0.28"
          strokeWidth="3"
          strokeLinecap="round"
          strokeLinejoin="round"
          transform="translate(0 1.4)"
        />
        <path
          className="home-logo-aura"
          d={dMainPath}
          pathLength="1"
          stroke="var(--home-logo-highlight)"
          strokeWidth="4.6"
          strokeLinecap="round"
          strokeLinejoin="round"
          filter={`url(#${glowFilter})`}
        />
        <path
          className="home-logo-stroke"
          d={dMainPath}
          pathLength="1"
          stroke={`url(#${arcGrad})`}
          strokeWidth="2.9"
          strokeLinecap="round"
          strokeLinejoin="round"
        />
        <path
          className="home-logo-tracer"
          d={dMainPath}
          pathLength="1"
          stroke="#ffffff"
          strokeWidth="2.4"
          strokeLinecap="round"
        />
        <g className="home-logo-head" style={{ offsetPath: `path("${dMainPath}")` }}>
          <circle r="3.1" fill="var(--home-logo-highlight)" opacity=".85" filter={`url(#${glowFilter})`} />
          <circle r="1.5" fill="var(--home-logo-head-core)" />
        </g>

        <path className="home-logo-spark" d={sparkPath} fill="#ffffff" />
      </svg>
    </div>
  );
}
