// SPDX-License-Identifier: AGPL-3.0-or-later
//
// picture.mjs: a picture to text: a paper cup and a saucer on a table.
import { execFileSync } from 'node:child_process'

export function makePicture(file, { w = 640, h = 480, color = '0x3b7dd8' } = {}) {
  execFileSync('ffmpeg', ['-y', '-loglevel', 'error', '-f', 'lavfi', '-i', `gradients=s=${w}x${h}:c0=0xf6e3c5:c1=0xd9a066:x0=0:y0=0:x1=${w}:y1=${h}:d=1`, '-vf',
    `drawbox=x=0:y=${Math.round(h * 0.72)}:w=${w}:h=${Math.round(h * 0.28)}:c=0x7a4b2a:t=fill,drawbox=x=${Math.round(w * 0.36)}:y=${Math.round(h * 0.36)}:w=${Math.round(w * 0.28)}:h=${Math.round(h * 0.38)}:c=${color}:t=fill,drawbox=x=${Math.round(w * 0.3)}:y=${Math.round(h * 0.74)}:w=${Math.round(w * 0.4)}:h=${Math.round(h * 0.03)}:c=0xf4f4f0:t=fill`,
    '-frames:v', '1', file], { stdio: 'pipe' })
}
