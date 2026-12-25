import { crc32, deflateSync } from 'node:zlib'

type Box = [x: number, y: number, width: number, height: number, colour: number]
const boxes: Record<string, Box[]> = {
  'saved-searches': [
    [0, 0, 960, 64, 0x1e3a8a], [32, 24, 90, 16, 0xffffff], [32, 104, 260, 26, 0x222222], [32, 160, 896, 44, 0xe4e4e7], [34, 162, 892, 40, 0xffffff], [48, 176, 180, 12, 0x71717a],
    [32, 236, 896, 72, 0xffe4e6], [32, 236, 6, 72, 0xe11d48], [60, 256, 320, 12, 0x9f1239], [60, 278, 220, 10, 0xbe5a70], [32, 340, 160, 40, 0x1e3a8a], [64, 354, 96, 12, 0xffffff],
  ],
  phone: [[0, 0, 390, 56, 0x1e3a8a], [16, 20, 70, 14, 0xffffff], [16, 84, 200, 22, 0x222222], [16, 130, 358, 44, 0xe4e4e7], [16, 200, 358, 90, 0xffe4e6], [30, 220, 230, 12, 0x9f1239], [16, 780, 358, 44, 0x1e3a8a]],
}

/** A drawing that stands for a screenshot, as a PNG. */
export function picture(name: string): Buffer {
  const [width, height, drawn] = name.includes('phone') ? [390, 844, boxes.phone!] : [960, 540, boxes['saved-searches']!]
  const rows = Buffer.alloc((width * 3 + 1) * height, 0xfa)
  for (let y = 0; y < height; y++) rows[y * (width * 3 + 1)] = 0
  for (const [x, y, w, h, colour] of drawn) {
    for (let i = y; i < y + h; i++) for (let k = x; k < x + w; k++) rows.writeUIntBE(colour, i * (width * 3 + 1) + 1 + k * 3, 3)
  }
  const chunk = (type: string, data: Buffer) => {
    const body = Buffer.concat([Buffer.from(type), data])
    const [size, sum] = [Buffer.alloc(4), Buffer.alloc(4)]
    size.writeUInt32BE(data.length)
    sum.writeUInt32BE(crc32(body))
    return Buffer.concat([size, body, sum])
  }
  const head = Buffer.alloc(13)
  head.writeUInt32BE(width, 0)
  head.writeUInt32BE(height, 4)
  head.set([8, 2, 0, 0, 0], 8)
  return Buffer.concat([Buffer.from([137, 80, 78, 71, 13, 10, 26, 10]), chunk('IHDR', head), chunk('IDAT', deflateSync(rows)), chunk('IEND', Buffer.alloc(0))])
}
