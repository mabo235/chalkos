# The documentation sites of chalkos and its flavors. They share chalkos's theme: the header with
# the switcher between the sites, the logo, font, palette and stylesheet. A flavor builds its site
# with mkSite from its pinned chalkos, so it gets theme changes when it updates the pin.
{
  # The Zensical theme directory. mkSite copies it to chalkos-theme next to the site's
  # zensical.toml, which must set it as custom_dir in [project.theme].
  theme = ../nix/docs/theme;

  # Fails when the navigation of a zensical.toml has a page that is missing from its docs_dir.
  checkNav = ../nix/docs/nav.py;

  # Builds the site of src, a directory with zensical.toml and its docs_dir. The build is strict, so
  # a broken link fails it. Zensical ignores missing pages in the navigation, so checkNav runs
  # first.
  mkSite =
    {
      pkgs,
      name,
      src,
    }:
    pkgs.runCommand name
      {
        nativeBuildInputs = [
          pkgs.zensical
          pkgs.python3
        ];
      }
      ''
        export HOME=$TMPDIR
        cp -r ${src} work
        chmod -R u+w work
        cd work
        cp -r --no-preserve=mode ${../nix/docs/theme} chalkos-theme
        python3 ${../nix/docs/nav.py} zensical.toml
        zensical build --strict --clean
        cp -r site $out
      '';
}
