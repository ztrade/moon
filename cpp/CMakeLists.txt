cmake_minimum_required(VERSION 3.20)
project(moon_cpp LANGUAGES CXX)

set(CMAKE_CXX_STANDARD 20)
set(CMAKE_CXX_STANDARD_REQUIRED ON)
set(CMAKE_CXX_EXTENSIONS OFF)

option(MOON_BUILD_TESTS "Build the C++ test suite" ON)
option(MOON_BUILD_RUNNER "Build the CLI runner" ON)
option(MOON_WITH_TAOS "Enable TDengine C API (libtaos) tick feed" ON)

set(TAOS_INCLUDE_DIR "" CACHE PATH "Directory containing taos.h")
set(TAOS_LIBRARY "" CACHE FILEPATH "Path to libtaos shared library")

set(MOON_HAVE_TAOS OFF)
if(MOON_WITH_TAOS)
  if(NOT TAOS_INCLUDE_DIR)
    find_path(TAOS_INCLUDE_DIR NAMES taos.h
      HINTS ENV TAOS_HOME
      PATH_SUFFIXES include
      PATHS /usr/local/taos /opt/taos)
  endif()
  if(NOT TAOS_LIBRARY)
    find_library(TAOS_LIBRARY NAMES taos
      HINTS ENV TAOS_HOME
      PATH_SUFFIXES lib
      PATHS /usr/local/taos /opt/taos)
  endif()
  if(TAOS_INCLUDE_DIR AND TAOS_LIBRARY)
    set(MOON_HAVE_TAOS ON)
    message(STATUS "TDengine C API: ${TAOS_LIBRARY}")
  else()
    message(STATUS "TDengine C API not found (taos.h/libtaos); building without TDengine support")
  endif()
endif()

add_library(moon STATIC
  src/types.cpp
  src/calendar.cpp
  src/aggregate.cpp
  src/json.cpp
  src/spec.cpp
  src/stats.cpp
  src/strategy.cpp
  src/strategy_ag.cpp
  src/backtest.cpp
  src/portfolio.cpp
  src/tdengine.cpp
  src/runner.cpp
)
target_include_directories(moon PUBLIC
  $<BUILD_INTERFACE:${CMAKE_CURRENT_SOURCE_DIR}/include>
  $<INSTALL_INTERFACE:include>
)
target_compile_options(moon PRIVATE -Wall -Wextra -Wpedantic)
if(MOON_HAVE_TAOS)
  target_compile_definitions(moon PRIVATE MOON_HAVE_TAOS=1)
  target_include_directories(moon PRIVATE ${TAOS_INCLUDE_DIR})
  target_link_libraries(moon PUBLIC ${TAOS_LIBRARY})
  get_filename_component(MOON_TAOS_LIB_DIR "${TAOS_LIBRARY}" DIRECTORY)
endif()

if(MOON_BUILD_TESTS)
  enable_testing()
  add_executable(moon_tests
    tests/test_main.cpp
    tests/test_core.cpp
    tests/test_backtest.cpp
    tests/test_portfolio.cpp
    tests/test_runner.cpp
    tests/test_tdengine.cpp
  )
  target_link_libraries(moon_tests PRIVATE moon)
  target_compile_options(moon_tests PRIVATE -Wall -Wextra -Wno-missing-field-initializers)
  if(MOON_HAVE_TAOS AND MOON_TAOS_LIB_DIR)
    set_target_properties(moon_tests PROPERTIES BUILD_RPATH "${MOON_TAOS_LIB_DIR}")
  endif()
  add_test(NAME moon_tests COMMAND moon_tests)
endif()

if(MOON_BUILD_RUNNER)
  add_executable(moon_runner
    src/runner_main.cpp
  )
  target_link_libraries(moon_runner PRIVATE moon)
  target_compile_options(moon_runner PRIVATE -Wall -Wextra)
  if(MOON_HAVE_TAOS AND MOON_TAOS_LIB_DIR)
    set_target_properties(moon_runner PROPERTIES BUILD_RPATH "${MOON_TAOS_LIB_DIR}")
  endif()
endif()
