package main

import (
	"embed"

	"github.com/egoist/mygo"
)

//go:embed icons/*.png
var artwork embed.FS

func iconData(name string) []byte {
	data, err := artwork.ReadFile("icons/" + name + ".png")
	if err != nil {
		panic(err)
	}
	return data
}

func icon(name string, template bool) *mygo.MenuIcon {
	image, err := mygo.NewMenuIcon(iconData(name), template)
	if err != nil {
		panic(err)
	}
	return image
}

var (
	readyIcon   = icon("online", false)
	offlineIcon = icon("offline", false)
	warningIcon = icon("warning", false)
	folderIcon  = icon("plain", false)
	gitIcon     = icon("git", false)
	hybridIcon  = icon("hybrid", false)
	refreshIcon = icon("refresh", true)
	powerIcon   = icon("power", true)
	deviceIcon  = icon("device", true)
	moreIcon    = icon("more", true)
)
