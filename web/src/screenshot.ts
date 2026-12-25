/** The server takes 700 KB, and the request around it is a third larger. */
export const maxPicture = 650 * 1024

/** Smaller and smaller, until one fits. Text stays readable for as long as possible. */
export const attempts = (width: number, height: number) =>
  [[2400, 0.85], [2000, 0.8], [1600, 0.75], [1200, 0.7], [800, 0.6]].map(([side, quality]) => {
    const scale = Math.min(1, side! / Math.max(width, height))
    return { width: Math.max(1, Math.round(width * scale)), height: Math.max(1, Math.round(height * scale)), quality: quality! }
  })

const dataURL = (blob: Blob) => new Promise<string>((resolve, reject) => {
  const reader = new FileReader()
  reader.onload = () => resolve(reader.result as string)
  reader.onerror = () => reject(reader.error)
  reader.readAsDataURL(blob)
})

/** A JPEG as a data URL, which the content policy lets the page show. */
async function pack(source: CanvasImageSource, width: number, height: number): Promise<string> {
  const canvas = document.createElement('canvas')
  for (const a of attempts(width, height)) {
    canvas.width = a.width
    canvas.height = a.height
    const paint = canvas.getContext('2d')!
    paint.fillStyle = 'white' // a JPEG has no transparency
    paint.fillRect(0, 0, a.width, a.height)
    paint.drawImage(source, 0, 0, a.width, a.height)
    const blob = await new Promise<Blob | null>((done) => canvas.toBlob(done, 'image/jpeg', a.quality))
    if (blob && blob.size <= maxPicture) return dataURL(blob)
  }
  throw new Error('This picture is too large.')
}

export async function fromFile(file: Blob): Promise<string> {
  const picture = await createImageBitmap(file).catch(() => { throw new Error('This file is not a picture that the browser can read.') })
  try {
    return await pack(picture, picture.width, picture.height)
  } finally {
    picture.close()
  }
}

export const canCapture = () => !!navigator.mediaDevices?.getDisplayMedia

/** One picture of the tab that the person picks, or nothing when they pick none. */
export async function capture(): Promise<string | undefined> {
  let stream: MediaStream
  try {
    const Controller = (window as unknown as { CaptureController?: new () => { setFocusBehavior(b: string): void } }).CaptureController
    const controller = Controller && new Controller()
    // Offer tabs first, leave out this window, and stay in it afterwards.
    const asked = navigator.mediaDevices.getDisplayMedia({ video: { displaySurface: 'browser' }, audio: false, selfBrowserSurface: 'exclude', controller } as DisplayMediaStreamOptions)
    stream = await asked
    try { controller?.setFocusBehavior('no-focus-change') } catch { /* only tabs and windows have one */ }
  } catch (e) {
    if (e instanceof DOMException && e.name === 'NotAllowedError') return undefined
    throw new Error('The browser could not take the picture. Paste one instead.')
  }
  try {
    const video = document.createElement('video')
    video.muted = true
    video.srcObject = stream
    await video.play()
    await new Promise((r) => setTimeout(r, 300)) // the first frame may still show the question of the browser
    return await pack(video, video.videoWidth, video.videoHeight)
  } finally {
    for (const track of stream.getTracks()) track.stop()
  }
}
