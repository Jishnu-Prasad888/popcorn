/**
 * Responsive artwork. The server keeps narrower copies of posters, backdrops
 * and stills, so a grid does not download and decode 780px pictures to show
 * them at a fraction of that.
 */

/** The widths the server will make (see artWidths in artvariant.go). */
const WIDTHS = [240, 360, 500, 780];

/** `sizes` for the shapes artwork is shown in; `auto` uses the laid-out width. */
export const SIZES = {
  poster: 'auto, (max-width: 599px) 33vw, 220px',
  landscape: 'auto, (max-width: 599px) 60vw, 380px',
  thumb: 'auto, 64px',
};

/** `<img>` attributes for an artwork URL; other URLs are used as they are. */
export function artImage(
  src: string,
  sizes: string,
): { src: string; srcSet?: string; sizes?: string } {
  if (!src.includes('/art/')) return { src };
  return {
    sizes,
    srcSet: WIDTHS.map((w) => `${src}&w=${w} ${w}w`).join(', '),
    src: `${src}&w=500`,
  };
}
