/** By its name. The server looks at the content and sends anything else as a download, which an image element refuses. */
export const isPicture = (name: string) => /\.(png|jpe?g|gif|webp)$/i.test(name)

/** A tar and most other files that are no text hold a zero byte. */
export const isText = (content: string) => !content.includes('\0') && !content.includes('\ufffd')

/** The name without its folders. */
export const baseName = (path: string) => path.slice(path.lastIndexOf('/') + 1)
